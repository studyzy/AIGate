// 契约类型测试：钉住上下游分离后的前端类型形状。
//
// 一部分断言在运行时检查字段集合，另一部分靠 `@ts-expect-error` 在 `tsc -b` 阶段
// 检查「不该存在的字段确实不存在」——后者只有类型真的收窄后才不会报 unused。

import { describe, expect, it } from "vitest";

import type {
  BindingRequest,
  Credential,
  KeyServiceModelBinding,
  PriceInput,
  ProviderModel,
  ProviderModelInput,
  ProviderModelPrice,
  ServiceModel,
  ServiceModelPreview,
  ServiceModelTarget,
  ServiceModelTargetInput,
  UsageLogRow,
  UsageSummary,
  UsageSummaryRow,
} from "./types";

const SERVICE_MODEL: ServiceModel = {
  id: 1,
  name: "gpt-4o",
  name_key: "gpt-4o",
  display_name: "GPT-4o",
  description: "",
  enabled: true,
  routing_strategy: "decision",
  routing_strategy_args: '{"decision_model_id":2}',
  context_window: 128000,
  max_output_tokens: 8192,
  supports_image: true,
  effort_levels: ["low", "high"],
  created_at: "2026-12-15T00:00:00Z",
  updated_at: "2026-12-15T00:00:00Z",
};

describe("TestServiceModelTypes", () => {
  it("models a downstream service model with routing fields", () => {
    // name_key 是只读派生列，数据面按它匹配；routing_strategy* 是策略私有配置。
    expect(Object.keys(SERVICE_MODEL).sort()).toEqual([
      "context_window",
      "created_at",
      "description",
      "display_name",
      "effort_levels",
      "enabled",
      "id",
      "max_output_tokens",
      "name",
      "name_key",
      "routing_strategy",
      "routing_strategy_args",
      "supports_image",
      "updated_at",
    ]);
    expect(SERVICE_MODEL.routing_strategy_args).toContain("decision_model_id");
  });

  it("binds keys to downstream service models by id", () => {
    const request: BindingRequest = { service_model_id: 1 };
    // 绑定只表达可见性：没有 role / sort_order / api_key。
    expect(Object.keys(request)).toEqual(["service_model_id"]);

    const binding: KeyServiceModelBinding = {
      service_model_id: 1,
      name: "gpt-4o",
      name_key: "gpt-4o",
      display_name: "GPT-4o",
      description: "",
      enabled: true,
      context_window: 128000,
      max_output_tokens: 8192,
      supports_image: true,
      effort_levels: "low,high",
    };
    expect(binding.service_model_id).toBe(1);
  });

  it("reads kind and protocol_type from the merged ai_model response", () => {
    // 合并后的响应带 kind=down；protocol_type 对 down 行为空串（只对 up 行有意义）。
    const down: ServiceModel = { ...SERVICE_MODEL, kind: "down", protocol_type: "" };
    expect(down.kind).toBe("down");
    expect(down.protocol_type).toBe("");
    expect(SERVICE_MODEL.id).toBe(1);
  });

  it("models target edges with scope and priority", () => {
    const target: ServiceModelTarget = {
      id: 3,
      service_model_id: 1,
      provider_model_id: 9,
      scope: "global",
      scope_id: 0,
      priority: 0,
      enabled: true,
      auto_created: false,
      created_at: "",
      updated_at: "",
    };
    expect(target.provider_model_id).toBe(9);
    expect(target.auto_created).toBe(false);

    const input: ServiceModelTargetInput = { provider_model_id: 9, scope: "key", scope_id: 4, priority: 1 };
    expect(input.scope).toBe("key");
  });

  it("reports the selected upstream model without a fallback flag", () => {
    const preview: ServiceModelPreview = {
      service_model_id: 1,
      strategy: "decision",
      provider_model_id: 9,
      model_id: "gpt-4o-2024",
      model_name: "GPT-4o snapshot",
      cause: "cheapest_capable",
    };
    expect(preview.provider_model_id).toBe(9);
    // 原生 primary 已删除，fallback 字段随之失效。
    // @ts-expect-error ServiceModelPreview 不再有 fallback
    const legacy: ServiceModelPreview = { ...preview, fallback: true };
    expect(legacy.service_model_id).toBe(1);
  });

  it("keeps the multi-secret credential shape", () => {
    // 裁决 36：凭据表与 /admin/credentials 契约完全不动。
    const credential: Credential = {
      id: 3,
      name: "vault",
      description: "",
      secrets: [
        { key: "api_key", value: "***", location: "header" },
        { key: "x-extra", value: "***", location: "header" },
      ],
      model_refs: 0,
      mcp_refs: 0,
      enabled: true,
      created_at: "",
      updated_at: "",
    };
    expect(credential.secrets.map((s) => s.key)).toEqual(["api_key", "x-extra"]);
    expect(Object.keys(credential.secrets[0]).sort()).toEqual(["key", "location", "value"]);
  });

  it("drops api_key and user_key_required from the upstream model contract", () => {
    const model: ProviderModel = {
      id: 2,
      kind: "up",
      provider: "openai",
      model_id: "gpt-4o",
      model_name: "GPT-4o",
      url: "https://api.openai.com/v1",
      credential_id: 3,
      protocol_type: "openai-completions",
      billing_mode: "per_token",
      custom_http_headers: null,
      quota_day: 0,
      enabled: true,
      currency: "USD",
      enable_peak_pricing: false,
      use_upstream_cost: false,
      context_window: 0,
      max_output_tokens: 0,
      rpm_limit: 0,
      tpm_limit: 0,
      supports_image: false,
      effort_levels: [],
      current_price: null,
      created_at: "",
      updated_at: "",
    };
    expect(model.credential_id).toBe(3);
    // 协议值读响应字段 protocol_type；kind 区分合并后的 up/down 行。
    expect(model.protocol_type).toBe("openai-completions");
    expect(model.kind).toBe("up");
    // @ts-expect-error 响应不再输出旧协议字段 model_type
    model.model_type = "openai-completions";

    const input: ProviderModelInput = {
      provider: "openai",
      model_id: "gpt-4o",
      model_name: "GPT-4o",
      url: "https://api.openai.com/v1",
    };
    // 请求体仍用 model_type 表示协议值（创建/更新 payload 不变）。
    const protocolInput: ProviderModelInput = { ...input, model_type: "openai-completions" };
    expect(protocolInput.model_type).toBe("openai-completions");
    // 上游模型不再接受模型自带的 api_key（裁决 36），BYOK 的 user_key_required 也一并删除。
    // @ts-expect-error api_key 不在上游模型契约里
    input.api_key = "sk-x";
    // @ts-expect-error user_key_required 已随 BYOK 删除
    input.user_key_required = true;
    expect(input.provider).toBe("openai");
  });

  it("keys prices by provider_model_id and usage by both dimensions", () => {
    const price: ProviderModelPrice = {
      id: 5,
      provider_model_id: 2,
      currency: "USD",
      effective_at: "",
      peak_hours: "{}",
      base: {
        input_nanos: "1500000000",
        output_nanos: "6000000000",
        cache_read_nanos: "150000000",
        cache_write_nanos: "3000000000",
      },
      rates: [
        {
          id: 7,
          component: "input",
          period: "peak",
          context_min_tokens: 128000,
          amount_nanos: "3000000000",
        },
      ],
      usage_count: 0,
      created_at: "",
    };
    expect(price.provider_model_id).toBe(2);
    expect(Object.keys(price.base).sort()).toEqual([
      "cache_read_nanos",
      "cache_write_nanos",
      "input_nanos",
      "output_nanos",
    ]);
    expect(Object.values(price.base).every((value) => typeof value === "string")).toBe(true);
    expect(price.base.input_nanos).toBe("1500000000");
    expect(Object.keys(price.rates[0]).sort()).toEqual([
      "amount_nanos",
      "component",
      "context_min_tokens",
      "id",
      "period",
    ]);
    expect(price.rates[0]).toEqual({
      id: 7,
      component: "input",
      period: "peak",
      context_min_tokens: 128000,
      amount_nanos: "3000000000",
    });
    expect(typeof price.rates[0].amount_nanos).toBe("string");

    const priceInput: PriceInput = {
      effective_at: "2026-12-15T00:00:00Z",
      peak_hours: "{}",
      base: price.base,
      rates: price.rates,
    };
    expect(typeof priceInput.base.output_nanos).toBe("string");
    // @ts-expect-error 旧峰谷微元字段已由 base/rates 取代
    priceInput.peak_input_hit_micros = 0;
    // @ts-expect-error 旧峰谷微元字段已由 base/rates 取代
    priceInput.peak_input_miss_micros = 0;
    // @ts-expect-error 旧峰谷微元字段已由 base/rates 取代
    priceInput.peak_output_micros = 0;
    // @ts-expect-error 旧峰谷微元字段已由 base/rates 取代
    priceInput.offpeak_input_hit_micros = 0;
    // @ts-expect-error 旧峰谷微元字段已由 base/rates 取代
    priceInput.offpeak_input_miss_micros = 0;
    // @ts-expect-error 旧峰谷微元字段已由 base/rates 取代
    priceInput.offpeak_output_micros = 0;
    // @ts-expect-error 旧峰谷微元字段已由 base/rates 取代
    price.peak_input_hit_micros = 0;
    // @ts-expect-error 旧峰谷微元字段已由 base/rates 取代
    price.peak_input_miss_micros = 0;
    // @ts-expect-error 旧峰谷微元字段已由 base/rates 取代
    price.peak_output_micros = 0;
    // @ts-expect-error 旧峰谷微元字段已由 base/rates 取代
    price.offpeak_input_hit_micros = 0;
    // @ts-expect-error 旧峰谷微元字段已由 base/rates 取代
    price.offpeak_input_miss_micros = 0;
    // @ts-expect-error 旧峰谷微元字段已由 base/rates 取代
    price.offpeak_output_micros = 0;

    const summary: UsageSummaryRow = {
      provider_model_id: 2,
      service_model_id: 1,
      prompt_tokens: 0,
      completion_tokens: 0,
      total_tokens: 0,
      prompt_cache_read_tokens: 0,
      prompt_cache_write_tokens: 0,
      request_count: 0,
      cost_vendor_nanos: "125000000",
      cost_platform_nanos: "1000000000",
    };
    expect(summary.service_model_id).toBe(1);
    expect(typeof summary.cost_vendor_nanos).toBe("string");
    expect(typeof summary.cost_platform_nanos).toBe("string");
    expect(summary.cost_vendor_nanos).toBe("125000000");
    expect(summary.cost_platform_nanos).toBe("1000000000");

    const envelope: UsageSummary = {
      group_by: "model",
      rows: [summary],
      total_cost_platform_nanos: "1000000000",
      platform_currency: "USD",
    };
    expect(typeof envelope.total_cost_platform_nanos).toBe("string");
    expect(envelope.total_cost_platform_nanos).toBe("1000000000");

    const log: UsageLogRow = {
      id: 1,
      api_key_id: 1,
      user_id: 1,
      group_id: 0,
      provider_model_id: 2,
      service_model_id: 1,
      model: "gpt-4o-2024",
      provider: "openai",
      prompt_tokens: 0,
      completion_tokens: 0,
      total_tokens: 0,
      prompt_cache_read_tokens: 0,
      prompt_cache_write_tokens: 0,
      status_code: 200,
      latency: 1,
      currency: "USD",
      cost_vendor_nanos: "125000000",
      cost_platform_nanos: "1000000000",
      created_at: "",
    };
    // 明细行同时带上下游两个维度：前者计价，后者是请求命中的对外名。
    expect([log.provider_model_id, log.service_model_id]).toEqual([2, 1]);
    expect(typeof log.cost_vendor_nanos).toBe("string");
    expect(typeof log.cost_platform_nanos).toBe("string");
    expect(log.cost_vendor_nanos).toBe("125000000");
    expect(log.cost_platform_nanos).toBe("1000000000");

    // @ts-expect-error 旧微元字段已改为 cost_vendor_nanos
    summary.cost_vendor_micros = 0;
    // @ts-expect-error 旧微元字段已改为 cost_platform_nanos
    summary.cost_platform_micros = 0;
    // @ts-expect-error 旧微元字段已改为 cost_vendor_nanos
    log.cost_vendor_micros = 0;
    // @ts-expect-error 旧微元字段已改为 cost_platform_nanos
    log.cost_platform_micros = 0;
    // @ts-expect-error 旧微元合计已改为 total_cost_platform_nanos
    envelope.total_cost_platform_micros = 0;
  });
});
