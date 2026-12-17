// 本环境 NODE_ENV=production 会加载 React 生产构建，@testing-library/react 的 act 不可用。
// vi.hoisted 先于所有 import 执行，把 React 切到 development 构建；用例结束后还原。
const ORIGINAL_NODE_ENV = vi.hoisted(() => {
  const original = process.env.NODE_ENV;
  process.env.NODE_ENV = "development";
  return original;
});

import "@testing-library/jest-dom/vitest";

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterAll, beforeEach, describe, expect, it, vi } from "vitest";

import type { PriceBase, PriceRate, ProviderModel, ProviderModelPrice } from "@/api/types";
import { setLang, translate } from "@/i18n";
import { api } from "@/lib/api";
import { ToastProvider } from "@/components/ui/Toast";

import { PriceEditor } from "./PriceEditor";

const STATE = vi.hoisted(() => ({
  prices: [] as unknown[],
  correctionPrice: null as unknown,
  affected: 2,
  skipped: 1,
  resynced: 0,
}));

// 只替身网络边界：组件仍走真实的 useQuery / React Query / i18n。
vi.mock("@/lib/api", () => ({
  api: vi.fn(async (path: string, init?: { method?: string; body?: string }) => {
    const url = String(path).split("?")[0];
    if (url === "/admin/provider-models/1/prices" && !init?.method) {
      return { prices: STATE.prices };
    }
    if (url === "/admin/provider-model-groups/1/prices" && init?.method === "POST") {
      return {};
    }
    if (url === "/admin/provider-model-groups/1" && init?.method === "PUT") {
      return {};
    }
    const correctMatch = url.match(/^\/admin\/provider-model-groups\/1\/prices\/(\d+)\/correct$/);
    if (correctMatch && init?.method === "POST") {
      const id = Number(correctMatch[1]);
      const corrected = STATE.correctionPrice as { id: number } | null;
      if (corrected) {
        STATE.prices = STATE.prices.map((p) => ((p as { id: number }).id === id ? corrected : p));
      }
      return {
        models: [],
        affected_usage_count: STATE.affected,
        skipped_upstream_count: STATE.skipped,
        resynced_usage_count: STATE.resynced,
      };
    }
    const deleteMatch = url.match(/^\/admin\/provider-model-groups\/1\/prices\/(\d+)$/);
    if (deleteMatch && init?.method === "DELETE") {
      const id = Number(deleteMatch[1]);
      STATE.prices = STATE.prices.filter((p) => (p as { id: number }).id !== id);
      return {};
    }
    return {};
  }),
}));

function makeModel(overrides: Partial<ProviderModel> = {}): ProviderModel {
  return {
    id: 1,
    provider: "openai",
    model_id: "mock",
    model_name: "Mock",
    url: "http://127.0.0.1:19090/v1",
    credential_id: 1,
    protocol_type: "openai-completions",
    billing_mode: "per_token",
    custom_http_headers: null,
    quota_day: 0,
    rpm_limit: 0,
    tpm_limit: 0,
    enabled: true,
    currency: "CNY",
    enable_peak_pricing: true,
    use_upstream_cost: false,
    context_window: 0,
    max_output_tokens: 0,
    supports_image: false,
    effort_levels: [],
    current_price: null,
    created_at: "",
    updated_at: "",
    ...overrides,
  };
}

function makePrice(overrides: Partial<ProviderModelPrice> = {}): ProviderModelPrice {
  const base: PriceBase = {
    input_nanos: "75000000",
    output_nanos: "4000000000",
    cache_read_nanos: "15000000",
    cache_write_nanos: "50000000",
  };
  const rates: PriceRate[] = [
    { id: 1, component: "output", period: "peak", context_min_tokens: 0, amount_nanos: "8000000000" },
  ];
  return {
    id: 7,
    provider_model_id: 1,
    currency: "CNY",
    effective_at: "2026-01-01T00:00:00Z",
    peak_hours: "{}",
    base,
    rates,
    usage_count: 0,
    created_at: "2026-01-01T00:00:00Z",
    ...overrides,
  };
}

function renderEditor(model = makeModel()) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <ToastProvider>
        <PriceEditor model={model} onClose={() => {}} />
      </ToastProvider>
    </QueryClientProvider>,
  );
}

function calls(method: string, pattern: RegExp) {
  return vi
    .mocked(api)
    .mock.calls.filter(([path, init]) => pattern.test(String(path)) && init?.method === method);
}

function postBody(pattern: RegExp): Record<string, unknown> {
  const call = calls("POST", pattern).at(-1);
  return JSON.parse(String(call?.[1]?.body ?? "{}")) as Record<string, unknown>;
}

describe("PriceEditor", () => {
  afterAll(() => {
    process.env.NODE_ENV = ORIGINAL_NODE_ENV;
  });

  beforeEach(() => {
    setLang("en");
    vi.mocked(api).mockClear();
    STATE.prices = [];
    STATE.correctionPrice = null;
    STATE.affected = 2;
    STATE.skipped = 1;
    STATE.resynced = 0;
  });

  it("renders four base inputs and submits nanos strings with an empty rates array", async () => {
    renderEditor(makeModel());
    const input = await screen.findByTestId("price-base-input_nanos");
    expect(screen.getByTestId("price-base-output_nanos")).toBeInTheDocument();
    expect(screen.getByTestId("price-base-cache_read_nanos")).toBeInTheDocument();
    expect(screen.getByTestId("price-base-cache_write_nanos")).toBeInTheDocument();
    expect(screen.getByText(translate("en", "price.rateEmpty"))).toBeInTheDocument();

    fireEvent.change(input, { target: { value: "0.075" } });
    fireEvent.change(screen.getByTestId("price-base-output_nanos"), { target: { value: "4" } });
    fireEvent.change(screen.getByTestId("price-base-cache_read_nanos"), { target: { value: "0.015" } });
    fireEvent.change(screen.getByTestId("price-base-cache_write_nanos"), { target: { value: "0.05" } });
    fireEvent.click(screen.getByTestId("price-submit-append"));

    await waitFor(() => expect(calls("POST", /^\/admin\/provider-model-groups\/1\/prices$/)).toHaveLength(1));
    const body = postBody(/^\/admin\/provider-model-groups\/1\/prices$/);
    expect(body.currency).toBe("CNY");
    expect(body.base).toEqual({
      input_nanos: "75000000",
      output_nanos: "4000000000",
      cache_read_nanos: "15000000",
      cache_write_nanos: "50000000",
    });
    for (const value of Object.values(body.base as Record<string, unknown>)) {
      expect(typeof value).toBe("string");
    }
    expect(body.rates).toEqual([]);
    expect(typeof body.effective_at).toBe("string");
  });

  it("adds, removes and submits rate rows with nanos amount strings", async () => {
    renderEditor(makeModel());
    await screen.findByTestId("price-base-input_nanos");

    fireEvent.click(screen.getByTestId("price-rate-add"));
    fireEvent.click(screen.getByTestId("price-rate-add"));
    fireEvent.click(screen.getByTestId("price-rate-add"));
    expect(screen.getByTestId("price-rate-2")).toBeInTheDocument();
    fireEvent.click(screen.getByTestId("price-rate-1-remove"));
    expect(screen.queryByTestId("price-rate-2")).toBeNull();
    expect(screen.getByTestId("price-rate-0")).toBeInTheDocument();
    expect(screen.getByTestId("price-rate-1")).toBeInTheDocument();

    fireEvent.change(screen.getByTestId("price-rate-0-component"), { target: { value: "output" } });
    fireEvent.change(screen.getByTestId("price-rate-0-period"), { target: { value: "peak" } });
    fireEvent.change(screen.getByTestId("price-rate-0-context"), { target: { value: "0" } });
    fireEvent.change(screen.getByTestId("price-rate-0-amount"), { target: { value: "8" } });
    fireEvent.change(screen.getByTestId("price-rate-1-component"), { target: { value: "cache_read" } });
    fireEvent.change(screen.getByTestId("price-rate-1-period"), { target: { value: "" } });
    fireEvent.change(screen.getByTestId("price-rate-1-context"), { target: { value: "128000" } });
    fireEvent.change(screen.getByTestId("price-rate-1-amount"), { target: { value: "0.5" } });
    fireEvent.click(screen.getByTestId("price-submit-append"));

    await waitFor(() => expect(calls("POST", /^\/admin\/provider-model-groups\/1\/prices$/)).toHaveLength(1));
    const body = postBody(/^\/admin\/provider-model-groups\/1\/prices$/);
    expect(body.rates).toEqual([
      { component: "output", period: "peak", context_min_tokens: 0, amount_nanos: "8000000000" },
      { component: "cache_read", period: "", context_min_tokens: 128000, amount_nanos: "500000000" },
    ]);
    for (const rate of body.rates as { amount_nanos: unknown }[]) {
      expect(typeof rate.amount_nanos).toBe("string");
    }
  });

  it("shows the wildcard-only hint when peak pricing is disabled", async () => {
    renderEditor(makeModel({ enable_peak_pricing: false }));
    const hint = await screen.findByTestId("price-peak-disabled-hint");
    expect(hint).toHaveTextContent(translate("en", "price.peakDisabledRatesHint"));
    expect(hint.textContent).toContain("only base prices and wildcard rates");
  });

  it("requires confirmation before submitting when cache write price is zero", async () => {
    renderEditor(makeModel());
    await screen.findByTestId("price-base-input_nanos");
    fireEvent.change(screen.getByTestId("price-base-input_nanos"), { target: { value: "1" } });
    fireEvent.click(screen.getByTestId("price-submit-append"));

    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent(translate("en", "price.cacheWriteFreeWarning"));
    expect(calls("POST", /^\/admin\/provider-model-groups\/1\/prices$/)).toHaveLength(0);

    fireEvent.click(within(dialog).getByRole("button", { name: "Confirm" }));
    await waitFor(() => expect(calls("POST", /^\/admin\/provider-model-groups\/1\/prices$/)).toHaveLength(1));
    const body = postBody(/^\/admin\/provider-model-groups\/1\/prices$/);
    expect((body.base as Record<string, string>).input_nanos).toBe("1000000000");
    expect((body.base as Record<string, string>).cache_write_nanos).toBe("0");
  });

  it("corrects a snapshot with readonly identity, blocks delete, and reports recalculated rows", async () => {
    const original = makePrice({ usage_count: 3 });
    STATE.prices = [original];
    STATE.correctionPrice = {
      ...original,
      base: { ...original.base, output_nanos: "2000000000" },
    };
    renderEditor(makeModel());

    const correctButton = await screen.findByTestId("price-row-correct-7");
    const deleteButton = screen.getByTestId("price-row-delete-7") as HTMLButtonElement;
    expect(deleteButton.disabled).toBe(true);
    expect(deleteButton).toHaveAttribute("title", translate("en", "price.deleteBlocked"));

    fireEvent.click(correctButton);
    expect(screen.getByTestId("price-submit-correct")).toBeInTheDocument();
    expect(screen.queryByTestId("price-submit-append")).toBeNull();
    const effective = screen.getByTestId("price-effective-at") as HTMLInputElement;
    expect(effective.readOnly).toBe(true);
    const currency = screen.getByTestId("price-currency-readonly") as HTMLInputElement;
    expect(currency.readOnly).toBe(true);
    expect(currency.value).toBe("CNY");
    expect((screen.getByTestId("price-base-output_nanos") as HTMLInputElement).value).toBe("4");
    expect((screen.getByTestId("price-rate-0-component") as HTMLSelectElement).value).toBe("output");
    expect((screen.getByTestId("price-rate-0-period") as HTMLSelectElement).value).toBe("peak");
    expect((screen.getByTestId("price-rate-0-context") as HTMLInputElement).value).toBe("0");
    expect((screen.getByTestId("price-rate-0-amount") as HTMLInputElement).value).toBe("8");

    fireEvent.change(screen.getByTestId("price-base-output_nanos"), { target: { value: "2" } });
    fireEvent.click(screen.getByTestId("price-submit-correct"));
    const confirm = await screen.findByRole("alertdialog");
    expect(confirm).toHaveTextContent(translate("en", "price.correctConfirm"));
    expect(within(confirm).getByRole("button", { name: "Confirm" })).toHaveClass("bg-red-600");
    expect(calls("POST", /^\/admin\/provider-model-groups\/1\/prices\/7\/correct$/)).toHaveLength(0);

    fireEvent.click(within(confirm).getByRole("button", { name: "Confirm" }));
    await waitFor(() => expect(calls("POST", /^\/admin\/provider-model-groups\/1\/prices\/7\/correct$/)).toHaveLength(1));
    const body = postBody(/^\/admin\/provider-model-groups\/1\/prices\/7\/correct$/);
    expect(body).not.toHaveProperty("currency");
    expect(body).not.toHaveProperty("effective_at");
    expect(body.base).toEqual({
      input_nanos: "75000000",
      output_nanos: "2000000000",
      cache_read_nanos: "15000000",
      cache_write_nanos: "50000000",
    });
    expect(body.rates).toEqual([
      { component: "output", period: "peak", context_min_tokens: 0, amount_nanos: "8000000000" },
    ]);

    const toastText = translate("en", "price.correctDone", { affected: 2, skipped: 1 });
    expect(await screen.findByText(toastText)).toBeInTheDocument();
    await waitFor(() => {
      const row = screen.getByTestId("price-version");
      expect(within(row).getByTestId("price-row-base")).toHaveTextContent("Output 2");
    });
    expect(screen.queryByTestId("price-submit-correct")).toBeNull();
  });

  it("preserves peak_hours when correcting while peak pricing is disabled", async () => {
    const peakHours = JSON.stringify({
      timezone: "Asia/Shanghai",
      windows: [{ days: [1, 2, 3, 4, 5], start: "09:00", end: "12:00" }],
    });
    STATE.prices = [makePrice({ peak_hours: peakHours })];
    renderEditor(makeModel({ enable_peak_pricing: false }));
    await screen.findByTestId("price-base-input_nanos");

    fireEvent.click(screen.getByTestId("price-row-correct-7"));
    expect((screen.getByTestId("peak-timezone") as HTMLSelectElement).value).toBe("Asia/Shanghai");
    fireEvent.click(screen.getByTestId("price-submit-correct"));
    const confirm = await screen.findByRole("alertdialog");
    fireEvent.click(within(confirm).getByRole("button", { name: "Confirm" }));

    await waitFor(() => expect(calls("POST", /^\/admin\/provider-model-groups\/1\/prices\/7\/correct$/)).toHaveLength(1));
    const body = postBody(/^\/admin\/provider-model-groups\/1\/prices\/7\/correct$/);
    expect(body.peak_hours).toBe(peakHours);
  });

  it("marks only a snapshot that is already effective as current", async () => {
    const future = makePrice({ id: 8, effective_at: "2999-01-01T00:00:00Z" });
    const past = makePrice({ id: 7, effective_at: "2000-01-01T00:00:00Z" });
    STATE.prices = [future, past];
    renderEditor(makeModel());
    await screen.findByTestId("price-versions");

    const rows = screen.getAllByTestId("price-version");
    expect(rows).toHaveLength(2);
    expect(within(rows[0]).queryByText(translate("en", "price.current"))).toBeNull();
    expect(within(rows[1]).getByText(translate("en", "price.current"))).toBeInTheDocument();
  });

  it("canonicalizes context_min_tokens when checking duplicates", async () => {
    renderEditor(makeModel());
    await screen.findByTestId("price-base-input_nanos");
    fireEvent.click(screen.getByTestId("price-rate-add"));
    fireEvent.click(screen.getByTestId("price-rate-add"));
    fireEvent.change(screen.getByTestId("price-rate-0-context"), { target: { value: "01" } });
    fireEvent.change(screen.getByTestId("price-rate-0-amount"), { target: { value: "1" } });
    fireEvent.change(screen.getByTestId("price-rate-1-context"), { target: { value: "1" } });
    fireEvent.change(screen.getByTestId("price-rate-1-amount"), { target: { value: "1" } });
    fireEvent.click(screen.getByTestId("price-submit-append"));

    expect(await screen.findByText(translate("en", "price.duplicateRate"))).toBeInTheDocument();
    expect(calls("POST", /^\/admin\/provider-model-groups\/1\/prices$/)).toHaveLength(0);
  });

  it("rejects context_min_tokens outside the safe integer range", async () => {
    renderEditor(makeModel());
    await screen.findByTestId("price-base-input_nanos");
    fireEvent.click(screen.getByTestId("price-rate-add"));
    fireEvent.change(screen.getByTestId("price-rate-0-amount"), { target: { value: "1" } });

    fireEvent.change(screen.getByTestId("price-rate-0-context"), { target: { value: "9223372036854775808" } });
    fireEvent.click(screen.getByTestId("price-submit-append"));
    expect(await screen.findByText(translate("en", "price.invalidContext"))).toBeInTheDocument();
    expect(calls("POST", /^\/admin\/provider-model-groups\/1\/prices$/)).toHaveLength(0);

    fireEvent.change(screen.getByTestId("price-rate-0-context"), { target: { value: "9007199254740993" } });
    fireEvent.click(screen.getByTestId("price-submit-append"));
    expect(calls("POST", /^\/admin\/provider-model-groups\/1\/prices$/)).toHaveLength(0);
  });

  it("disables deleting snapshots while a correction is in progress", async () => {
    STATE.prices = [makePrice({ id: 7, usage_count: 0 })];
    renderEditor(makeModel());
    const correct = await screen.findByTestId("price-row-correct-7");
    const del = screen.getByTestId("price-row-delete-7") as HTMLButtonElement;
    expect(del.disabled).toBe(false);

    fireEvent.click(correct);
    expect(del.disabled).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: translate("en", "common.cancel") }));
    expect(del.disabled).toBe(false);
  });
});
