// 本环境 NODE_ENV=production 会加载 React 生产构建，@testing-library/react 的 act 不可用。
// vi.hoisted 先于所有 import 执行，把 React 切到 development 构建；用例结束后还原。
const ORIGINAL_NODE_ENV = vi.hoisted(() => {
  const original = process.env.NODE_ENV;
  process.env.NODE_ENV = "development";
  return original;
});

import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterAll, beforeEach, describe, expect, it, vi } from "vitest";

import type { Credential, ProviderModel } from "@/api/types";
import { ToastProvider } from "@/components/ui/Toast";
import { setLang } from "@/i18n";
import { api } from "@/lib/api";

import { ProvidersPage } from "./index";

vi.mock("@/lib/api", () => ({ api: vi.fn() }));

const credentials: Credential[] = [
  { id: 1, name: "cred-one", description: "", secrets: [], enabled: true, model_refs: 1, mcp_refs: 0, created_at: "", updated_at: "" },
  { id: 2, name: "cred-two", description: "", secrets: [], enabled: true, model_refs: 1, mcp_refs: 0, created_at: "", updated_at: "" },
  { id: 3, name: "cred-three", description: "", secrets: [], enabled: true, model_refs: 0, mcp_refs: 0, created_at: "", updated_at: "" },
];

function row(over: Partial<ProviderModel>): ProviderModel {
  return {
    id: 1,
    provider: "openai",
    model_id: "gpt-4o",
    model_name: "GPT-4o",
    url: "http://up/v1",
    credential_id: 1,
    protocol_type: "openai-completions",
    billing_mode: "per_token",
    custom_http_headers: null,
    compat_options: {},
    quota_day: -1,
    rpm_limit: 0,
    tpm_limit: 0,
    enabled: true,
    currency: "USD",
    enable_peak_pricing: false,
    use_upstream_cost: true,
    context_window: 128000,
    max_output_tokens: 8192,
    supports_image: false,
    effort_levels: ["high"],
    current_price: null,
    created_at: "",
    updated_at: "",
    ...over,
  };
}

const baseModels: ProviderModel[] = [
  row({ id: 10, credential_id: 1 }),
  row({ id: 11, credential_id: 2 }),
  row({ id: 12, model_id: "gpt-mini", model_name: "GPT Mini", credential_id: 1 }),
];

type InstallApiOptions = {
  failCreateGroup?: string;
  failModelPut?: Record<number, string>;
  failVariantPost?: Record<number, string>;
  applyVariantPosts?: boolean;
  discover?: { ok: boolean; models?: string[]; model_info?: Array<Record<string, unknown>> };
};

function installApi(
  models: ProviderModel[] = baseModels,
  prices: unknown[] = [],
  options: InstallApiOptions = {},
) {
  let currentModels = models.slice();
  let currentPrices = prices.slice();
  let nextCreatedID = 1000;
  vi.mocked(api).mockImplementation((path: string, init?: RequestInit) => {
    const method = init?.method ?? "GET";
    const body = init?.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : null;
    const rejectUnknown = () => Promise.reject(new Error(`unexpected API call: ${method} ${path}`));

    if (path === "/admin/provider-models" && method === "GET") return Promise.resolve({ models: currentModels });
    if (path === "/admin/credentials" && method === "GET") return Promise.resolve({ credentials });
    if (path === "/admin/service-models" && method === "GET") {
      return Promise.resolve({ service_models: [] });
    }
    if (path === "/admin/provider-models/discover" && method === "POST") {
      return Promise.resolve(options.discover ?? { ok: true, models: ["discovered-model"] });
    }
    if (/^\/admin\/provider-models\/\d+\/prices$/.test(path) && method === "GET") {
      return Promise.resolve({ prices: currentPrices });
    }
    if (/^\/admin\/provider-models\/\d+\/connectivity$/.test(path) && method === "POST") {
      return Promise.resolve({ ok: true, latency_ms: 12 });
    }
    const modelMatch = path.match(/^\/admin\/provider-models\/(\d+)$/);
    if (modelMatch) {
      const id = Number(modelMatch[1]);
      if (method === "PUT" && body) {
        const failure = options.failModelPut?.[id];
        if (failure) return Promise.reject(new Error(failure));
        const patch = body as Partial<ProviderModel>;
        currentModels = currentModels.map((m) => (m.id === id ? { ...m, ...patch } : m));
        return Promise.resolve({});
      }
      if (method === "DELETE") {
        currentModels = currentModels.filter((m) => m.id !== id);
        return Promise.resolve({});
      }
    }
    if (path === "/admin/provider-model-groups" && method === "POST") {
      if (options.failCreateGroup) return Promise.reject(new Error(options.failCreateGroup));
      const rawIDs = body?.credential_ids;
      const credIDs = Array.isArray(rawIDs) ? rawIDs.map(Number) : [];
      const created = credIDs.map((credID) => ({
        ...(body ?? {}),
        id: nextCreatedID++,
        credential_id: credID,
      }));
      return Promise.resolve({ models: created });
    }
    if (/^\/admin\/provider-model-groups\/\d+$/.test(path) && (method === "PUT" || method === "DELETE")) {
      return Promise.resolve({});
    }
    const variantMatch = path.match(/^\/admin\/provider-model-groups\/(\d+)\/variants$/);
    if (variantMatch && method === "POST") {
      const groupID = Number(variantMatch[1]);
      const failure = options.failVariantPost?.[groupID];
      if (failure) return Promise.reject(new Error(failure));
      if (options.applyVariantPosts) {
        const rep = currentModels.find((m) => m.id === groupID);
        if (rep) {
          const credID = Number(body?.credential_id ?? 0);
          currentModels = [...currentModels, { ...rep, id: nextCreatedID++, credential_id: credID }];
        }
      }
      return Promise.resolve({});
    }
    if (/^\/admin\/provider-model-groups\/\d+\/prices$/.test(path) && method === "POST") {
      return Promise.resolve({ models: [] });
    }
    const priceCorrectMatch = path.match(/^\/admin\/provider-model-groups\/(\d+)\/prices\/(\d+)\/correct$/);
    if (priceCorrectMatch && method === "POST" && body) {
      const priceID = Number(priceCorrectMatch[2]);
      currentPrices = currentPrices.map((p) => {
        const row = p as { id: number };
        return row.id === priceID
          ? { ...row, peak_hours: body.peak_hours, base: body.base, rates: body.rates }
          : p;
      });
      return Promise.resolve({
        models: [],
        affected_usage_count: 2,
        skipped_upstream_count: 0,
        resynced_usage_count: 0,
      });
    }
    const priceDeleteMatch = path.match(/^\/admin\/provider-model-groups\/\d+\/prices\/(\d+)$/);
    if (priceDeleteMatch && method === "DELETE") {
      const priceID = Number(priceDeleteMatch[1]);
      currentPrices = currentPrices.filter((p) => (p as { id: number }).id !== priceID);
      return Promise.resolve({});
    }
    return rejectUnknown();
  });
}

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <ToastProvider>
        <MemoryRouter future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
          <ProvidersPage />
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

// ServiceModelsProbe 只代表另一个正在观察 ["service-models"] 的页面（模型服务页）：
// 供应商保存后必须失效这份缓存，探针才会重新拉取。
function ServiceModelsProbe() {
  useQuery({
    queryKey: ["service-models"],
    queryFn: () => api<{ service_models: unknown[] }>("/admin/service-models"),
  });
  return null;
}

function renderPageWithServiceModelsProbe() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <ToastProvider>
        <MemoryRouter future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
          <ServiceModelsProbe />
          <ProvidersPage />
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

async function expandProvider() {
  const providerRow = await screen.findByTestId("provider-row-openai");
  fireEvent.click(within(providerRow).getByRole("button", { name: /openai/i }));
  return providerRow;
}

function apiCalls(path: string, method: string) {
  return vi
    .mocked(api)
    .mock.calls.filter(([p, init]) => p === path && (init?.method ?? "GET") === method)
    .map(([, init]) => (init?.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : {}));
}

describe("ProvidersPage", () => {
  afterAll(() => {
    process.env.NODE_ENV = ORIGINAL_NODE_ENV;
  });

  beforeEach(() => {
    setLang("en");
    vi.mocked(api).mockReset();
    installApi();
  });

  it("aggregates models by model group and edits model-level fields via the group endpoint", async () => {
    renderPage();
    const providerRow = await expandProvider();
    expect(within(providerRow).getByText("cred-one, cred-two")).toBeTruthy();
    expect(within(providerRow).getByText("2")).toBeTruthy();

    const modelRow = await screen.findByTestId("model-row-gpt-4o");
    expect(within(modelRow).getByText("2 variant(s)")).toBeTruthy();
    expect(within(modelRow).getByTestId("model-price-status").textContent).toContain("No price");
    expect(screen.getAllByTestId("model-row-gpt-4o")).toHaveLength(1);

    fireEvent.click(within(modelRow).getByRole("button", { name: "Edit" }));
    const drawer = await screen.findByRole("dialog", { name: "Edit model" });
    const context = within(drawer).getByTestId("model-context-window") as HTMLInputElement;
    expect(context.value).toBe("128000");
    fireEvent.change(context, { target: { value: "256000" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(apiCalls("/admin/provider-model-groups/10", "PUT")).toEqual([
        {
          model_name: "GPT-4o",
          quota_day: -1,
          rpm_limit: 0,
          tpm_limit: 0,
          context_window: 256000,
          max_output_tokens: 8192,
          supports_image: false,
          effort_levels: ["high"],
        },
      ]);
    });
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "Edit model" })).toBeNull();
    });
  });

  it("toggles enabled state for all variants in a model group from the model row", async () => {
    renderPage();
    const providerRow = await expandProvider();
    expect(within(providerRow).getByRole("button", { name: "Disable all" })).toBeTruthy();
    const modelRow = await screen.findByTestId("model-row-gpt-4o");
    expect(within(modelRow).getByTestId("model-enabled-summary").textContent).toBe("2/2");

    fireEvent.click(within(modelRow).getByRole("button", { name: "Disable all" }));
    await waitFor(() => {
      expect(apiCalls("/admin/provider-models/10", "PUT")).toEqual([{ enabled: false }]);
      expect(apiCalls("/admin/provider-models/11", "PUT")).toEqual([{ enabled: false }]);
    });
    expect(apiCalls("/admin/provider-models/12", "PUT")).toHaveLength(0);
    await waitFor(() => {
      expect(within(screen.getByTestId("model-row-gpt-4o")).getByTestId("model-enabled-summary").textContent).toBe("0/2");
    });
    expect(within(screen.getByTestId("model-row-gpt-4o")).getByRole("button", { name: "Enable all" })).toBeTruthy();

    fireEvent.click(within(screen.getByTestId("model-row-gpt-4o")).getByRole("button", { name: "Enable all" }));
    await waitFor(() => {
      expect(apiCalls("/admin/provider-models/10", "PUT")).toEqual([{ enabled: false }, { enabled: true }]);
      expect(apiCalls("/admin/provider-models/11", "PUT")).toEqual([{ enabled: false }, { enabled: true }]);
    });
    await waitFor(() => {
      expect(within(screen.getByTestId("model-row-gpt-4o")).getByTestId("model-enabled-summary").textContent).toBe("2/2");
    });
  });

  it("reports partial failures when batch toggling a model group", async () => {
    installApi(baseModels, [], { failModelPut: { 11: "row locked" } });
    renderPage();
    await expandProvider();
    const modelRow = await screen.findByTestId("model-row-gpt-4o");
    fireEvent.click(within(modelRow).getByRole("button", { name: "Disable all" }));
    const message = "1 of 2 operations failed: row locked";
    await waitFor(() => {
      expect(screen.getAllByText(message).length).toBeGreaterThan(0);
    });
    await waitFor(() => {
      expect(within(screen.getByTestId("model-row-gpt-4o")).getByTestId("model-enabled-summary").textContent).toBe("1/2");
    });
    expect(apiCalls("/admin/provider-models/10", "PUT")).toEqual([{ enabled: false }]);
    expect(apiCalls("/admin/provider-models/11", "PUT")).toEqual([{ enabled: false }]);
  });

  it("batches enable and disable for all variants in the model drawer", async () => {
    renderPage();
    await expandProvider();
    const modelRow = await screen.findByTestId("model-row-gpt-4o");
    fireEvent.click(within(modelRow).getByRole("button", { name: "Edit" }));
    const drawer = await screen.findByRole("dialog", { name: "Edit model" });

    fireEvent.click(within(drawer).getByRole("button", { name: "Disable all" }));
    await waitFor(() => {
      expect(apiCalls("/admin/provider-models/10", "PUT")).toEqual([{ enabled: false }]);
      expect(apiCalls("/admin/provider-models/11", "PUT")).toEqual([{ enabled: false }]);
    });
    await waitFor(() => {
      expect(within(within(drawer).getByTestId("variant-row-10")).getByText("Disabled")).toBeTruthy();
    });

    fireEvent.click(within(drawer).getByRole("button", { name: "Enable all" }));
    await waitFor(() => {
      expect(apiCalls("/admin/provider-models/10", "PUT")).toEqual([{ enabled: false }, { enabled: true }]);
      expect(apiCalls("/admin/provider-models/11", "PUT")).toEqual([{ enabled: false }, { enabled: true }]);
    });
    await waitFor(() => {
      expect(within(within(drawer).getByTestId("variant-row-10")).getByText("Enabled")).toBeTruthy();
    });
  });

  it("creates a provider with multiple credentials via the group endpoint", async () => {
    renderPage();
    await screen.findByTestId("provider-row-openai");

    fireEvent.click(screen.getByRole("button", { name: "New provider" }));
    const drawer = await screen.findByRole("dialog", { name: "New provider" });
    fireEvent.change(within(drawer).getByTestId("provider-input"), { target: { value: "new-prov" } });
    fireEvent.change(within(drawer).getByLabelText("Endpoint"), { target: { value: "http://new/v1" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add model" }));
    fireEvent.change(within(drawer).getByTestId("manual-model-id"), { target: { value: "new-model" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add" }));

    // 未选择任何凭据时保存被拦住。
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    expect((await within(drawer).findAllByText("Select at least one credential (or No credential)")).length).toBeGreaterThan(0);
    expect(apiCalls("/admin/provider-model-groups", "POST")).toHaveLength(0);

    await within(drawer).findByTestId("provider-credential-1");
    fireEvent.click(within(drawer).getByTestId("provider-credential-1"));
    fireEvent.click(within(drawer).getByTestId("provider-credential-2"));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      const calls = apiCalls("/admin/provider-model-groups", "POST");
      expect(calls).toHaveLength(1);
      expect(calls[0]).toMatchObject({
        provider: "new-prov",
        model_id: "new-model",
        url: "http://new/v1",
        credential_ids: [1, 2],
      });
    });
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "New provider" })).toBeNull();
    });
  });

  it("invalidates the service-model list after a provider is saved", async () => {
    renderPageWithServiceModelsProbe();
    await screen.findByTestId("provider-row-openai");
    await waitFor(() => {
      expect(apiCalls("/admin/service-models", "GET")).toHaveLength(1);
    });

    fireEvent.click(screen.getByRole("button", { name: "New provider" }));
    const drawer = await screen.findByRole("dialog", { name: "New provider" });
    fireEvent.change(within(drawer).getByTestId("provider-input"), { target: { value: "new-prov" } });
    fireEvent.change(within(drawer).getByLabelText("Endpoint"), { target: { value: "http://new/v1" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add model" }));
    fireEvent.change(within(drawer).getByTestId("manual-model-id"), { target: { value: "new-model" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add" }));
    await within(drawer).findByTestId("provider-credential-1");
    fireEvent.click(within(drawer).getByTestId("provider-credential-1"));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(apiCalls("/admin/service-models", "GET")).toHaveLength(2);
    });
  });

  it("diffs credentials when editing a provider: adds variants and removes rows", async () => {
    renderPage();
    await expandProvider();
    const providerRow = screen.getByTestId("provider-row-openai");
    fireEvent.click(within(providerRow).getByRole("button", { name: "Edit" }));
    const drawer = await screen.findByRole("dialog", { name: "Edit provider" });
    expect(within(drawer).getByTestId("existing-model-gpt-4o").textContent).toContain("2 variant(s)");
    expect(within(drawer).getByTestId("existing-model-gpt-mini").textContent).toContain("1 variant(s)");

    // 移除 cred-two（删除对应行），新增 cred-three（给每个模型组加一条变体）。
    await within(drawer).findByTestId("provider-credential-2");
    fireEvent.click(within(drawer).getByTestId("provider-credential-2"));
    fireEvent.click(within(drawer).getByTestId("provider-credential-3"));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(apiCalls("/admin/provider-model-groups/10/variants", "POST")).toEqual([{ credential_id: 3 }]);
      expect(apiCalls("/admin/provider-model-groups/12/variants", "POST")).toEqual([{ credential_id: 3 }]);
    });
    expect(apiCalls("/admin/provider-models/11", "DELETE")).toEqual([{}]);
    expect(apiCalls("/admin/provider-models/10", "PUT")).toHaveLength(0);
  });

  it("manages credential variants from the expanded model row", async () => {
    renderPage();
    await expandProvider();
    const modelRow = await screen.findByTestId("model-row-gpt-4o");
    fireEvent.click(within(modelRow).getByRole("button", { name: "Expand" }));

    expect(await screen.findByTestId("variant-row-10")).toBeTruthy();
    expect(screen.getByTestId("variant-row-11")).toBeTruthy();

    // 下拉排除组内已用凭据，只留下 cred-three 与无凭据。
    const addSelect = screen.getByTestId("add-variant-credential-10") as HTMLSelectElement;
    expect(addSelect.getAttribute("aria-label")).toBe("Select credential");
    const optionLabels = [...addSelect.options].map((o) => o.textContent);
    expect(optionLabels).toEqual(["cred-three", "No credential (local, no auth)"]);
    fireEvent.change(addSelect, { target: { value: "3" } });
    fireEvent.click(screen.getByRole("button", { name: "Add credential variant" }));
    await waitFor(() => {
      expect(apiCalls("/admin/provider-model-groups/10/variants", "POST")).toEqual([{ credential_id: 3 }]);
    });

    // 编辑单条变体只走行级 PUT；凭据下拉排除同组其他行已用的 cred-one，保留当前值。
    fireEvent.click(within(screen.getByTestId("variant-row-11")).getByRole("button", { name: "Edit" }));
    const variantDrawer = await screen.findByRole("dialog", { name: "Edit credential variant" });
    const variantCredential = within(variantDrawer).getByTestId("variant-credential") as HTMLSelectElement;
    expect([...variantCredential.options].map((o) => o.textContent)).toEqual([
      "No credential (local, no auth)",
      "cred-two",
      "cred-three",
    ]);
    expect(variantCredential.value).toBe("2");
    fireEvent.change(within(variantDrawer).getByTestId("variant-url"), { target: { value: "http://changed/v1" } });
    fireEvent.click(within(variantDrawer).getByRole("button", { name: "Save" }));
    await waitFor(() => {
      expect(apiCalls("/admin/provider-models/11", "PUT")).toEqual([
        { credential_id: 2, url: "http://changed/v1", enabled: true },
      ]);
    });

    // 删除变体走行级 DELETE。
    fireEvent.click(within(screen.getByTestId("variant-row-10")).getByRole("button", { name: "Delete" }));
    const confirm = await screen.findByRole("alertdialog", { name: "Delete" });
    fireEvent.click(within(confirm).getByRole("button", { name: "Confirm" }));
    await waitFor(() => {
      expect(apiCalls("/admin/provider-models/10", "DELETE")).toEqual([{}]);
    });
  });

  it("uses model-group endpoints in the price drawer and corrects a snapshot", async () => {
    const price = {
      id: 99,
      provider_model_id: 12,
      currency: "USD",
      effective_at: "2026-01-01T00:00:00Z",
      peak_hours: "{}",
      base: { input_nanos: "0", output_nanos: "0", cache_read_nanos: "0", cache_write_nanos: "0" },
      rates: [],
      usage_count: 0,
      created_at: "",
    };
    installApi(baseModels, [price]);
    renderPage();
    await expandProvider();
    const modelRow = await screen.findByTestId("model-row-gpt-mini");
    fireEvent.click(within(modelRow).getByRole("button", { name: "Prices" }));
    const drawer = await screen.findByRole("dialog", { name: "Prices" });

    fireEvent.click(await within(drawer).findByRole("button", { name: "Save settings" }));
    await waitFor(() => {
      expect(apiCalls("/admin/provider-model-groups/12", "PUT")).toEqual([
        { currency: "USD", enable_peak_pricing: false, use_upstream_cost: true },
      ]);
    });

    fireEvent.click(await within(drawer).findByTestId("price-row-correct-99"));
    fireEvent.change(within(drawer).getByTestId("price-base-output_nanos"), { target: { value: "2" } });
    fireEvent.click(within(drawer).getByTestId("price-submit-correct"));
    const correctConfirm = await screen.findByRole("alertdialog", { name: "Correct and recalculate history" });
    fireEvent.click(within(correctConfirm).getByRole("button", { name: "Confirm" }));
    await waitFor(() => {
      expect(apiCalls("/admin/provider-model-groups/12/prices/99/correct", "POST")).toEqual([
        {
          peak_hours: "{}",
          base: { input_nanos: "0", output_nanos: "2000000000", cache_read_nanos: "0", cache_write_nanos: "0" },
          rates: [],
        },
      ]);
    });

    fireEvent.click(await within(drawer).findByTestId("price-submit-append"));
    await waitFor(() => {
      expect(apiCalls("/admin/provider-model-groups/12/prices", "POST")).toHaveLength(1);
    });

    fireEvent.click(within(within(drawer).getByTestId("price-version")).getByRole("button", { name: "Delete" }));
    const confirm = await screen.findByRole("alertdialog", { name: "Delete" });
    fireEvent.click(within(confirm).getByRole("button", { name: "Confirm" }));
    await waitFor(() => {
      expect(apiCalls("/admin/provider-model-groups/12/prices/99", "DELETE")).toEqual([{}]);
    });
  });

  it("fetches discovered models with credential_id and without api_key", async () => {
    renderPage();
    await screen.findByTestId("provider-row-openai");

    fireEvent.click(screen.getByRole("button", { name: "New provider" }));
    const drawer = await screen.findByRole("dialog", { name: "New provider" });
    fireEvent.change(within(drawer).getByTestId("provider-input"), { target: { value: "new-prov" } });
    fireEvent.change(within(drawer).getByLabelText("Endpoint"), { target: { value: "http://new/v1" } });

    // 未选择凭据时拒绝拉取并显示必选错误。
    fireEvent.click(within(drawer).getByRole("button", { name: "Fetch models" }));
    await waitFor(() => {
      const errors = [...drawer.querySelectorAll("p.text-red-600")].map((el) => el.textContent);
      expect(errors).toContain("Select at least one credential (or No credential)");
    });
    expect(apiCalls("/admin/provider-models/discover", "POST")).toHaveLength(0);

    // 选择「无凭据」时显式发送 credential_id: 0。
    fireEvent.click(within(drawer).getByTestId("provider-credential-none"));
    fireEvent.click(within(drawer).getByRole("button", { name: "Fetch models" }));
    await waitFor(() => {
      expect(apiCalls("/admin/provider-models/discover", "POST")).toEqual([
        { model_type: "openai-completions", url: "http://new/v1", credential_id: 0 },
      ]);
    });
    await waitFor(() => {
      const fetchButton = within(drawer).getByRole("button", { name: "Fetch models" }) as HTMLButtonElement;
      expect(fetchButton.disabled).toBe(false);
    });

    // 选择真实凭据时只传 credential_id，绝不携带明文 api_key。
    fireEvent.click(within(drawer).getByTestId("provider-credential-1"));
    fireEvent.click(within(drawer).getByRole("button", { name: "Fetch models" }));
    await waitFor(() => {
      const calls = apiCalls("/admin/provider-models/discover", "POST");
      expect(calls).toHaveLength(2);
      expect(calls[1]).toEqual({ model_type: "openai-completions", url: "http://new/v1", credential_id: 1 });
      expect(calls[1]).not.toHaveProperty("api_key");
    });
  });

  it("offers openai-embeddings in the model type select and sends it on create", async () => {
    renderPage();
    await screen.findByTestId("provider-row-openai");
    fireEvent.click(screen.getByRole("button", { name: "New provider" }));
    const drawer = await screen.findByRole("dialog", { name: "New provider" });
    const select = within(drawer).getByLabelText("Model type") as HTMLSelectElement;
    expect([...select.options].map((o) => o.value)).toContain("openai-embeddings");

    fireEvent.change(within(drawer).getByTestId("provider-input"), { target: { value: "embed-prov" } });
    fireEvent.change(within(drawer).getByLabelText("Endpoint"), { target: { value: "http://embed/v1" } });
    fireEvent.change(select, { target: { value: "openai-embeddings" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add model" }));
    fireEvent.change(within(drawer).getByTestId("manual-model-id"), { target: { value: "text-embedding-3-small" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add" }));
    await within(drawer).findByTestId("provider-credential-none");
    fireEvent.click(within(drawer).getByTestId("provider-credential-none"));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    await waitFor(() => {
      const calls = apiCalls("/admin/provider-model-groups", "POST");
      expect(calls).toHaveLength(1);
      expect(calls[0]).toMatchObject({
        provider: "embed-prov",
        model_id: "text-embedding-3-small",
        model_type: "openai-embeddings",
        credential_ids: [0],
      });
    });
  });

  it("maps discovered mode to protocol on create and stops offering systemone", async () => {
    installApi(baseModels, [], {
      discover: {
        ok: true,
        models: ["lay-decision", "emb-a", "chat-a", "no-mode-a"],
        model_info: [
          { id: "lay-decision", mode: "decisions" },
          { id: "emb-a", mode: "embedding" },
          { id: "chat-a", mode: "chat" },
          { id: "no-mode-a" },
        ],
      },
    });
    renderPage();
    await screen.findByTestId("provider-row-openai");
    fireEvent.click(screen.getByRole("button", { name: "New provider" }));
    const drawer = await screen.findByRole("dialog", { name: "New provider" });

    const select = within(drawer).getByLabelText("Model type") as HTMLSelectElement;
    expect([...select.options].map((o) => o.value)).not.toContain("systemone");
    expect([...select.options].map((o) => o.value)).toContain("openai-decisions");

    fireEvent.change(within(drawer).getByTestId("provider-input"), { target: { value: "mixed-prov" } });
    fireEvent.change(within(drawer).getByLabelText("Endpoint"), { target: { value: "http://mixed/v1" } });
    fireEvent.change(select, { target: { value: "anthropic-messages" } });
    fireEvent.click(within(drawer).getByTestId("provider-credential-none"));
    fireEvent.click(within(drawer).getByRole("button", { name: "Fetch models" }));

    await within(drawer).findByTestId("fetch-meta-lay-decision");
    // 上游声明的 mode 标签展示在拉取列表里。
    expect(within(drawer).getByTestId("fetch-meta-lay-decision").textContent).toContain("Decisions");
    expect(within(drawer).getByTestId("fetch-meta-emb-a").textContent).toContain("Embedding");
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      const calls = apiCalls("/admin/provider-model-groups", "POST");
      expect(calls).toHaveLength(4);
      const byModel = new Map(calls.map((c) => [c.model_id as string, c]));
      expect(byModel.get("lay-decision")).toMatchObject({ model_type: "openai-decisions" });
      expect(byModel.get("emb-a")).toMatchObject({ model_type: "openai-embeddings" });
      expect(byModel.get("chat-a")).toMatchObject({ model_type: "anthropic-messages" });
      expect(byModel.get("no-mode-a")).toMatchObject({ model_type: "anthropic-messages" });
    });
  });

  it("keeps the current systemone protocol visible when editing a legacy systemone provider", async () => {
    installApi([row({ id: 30, credential_id: 1, protocol_type: "systemone", provider: "sys", model_id: "sys-model" })]);
    renderPage();
    await screen.findByTestId("provider-row-sys");
    const providerRow = screen.getByTestId("provider-row-sys");
    fireEvent.click(within(providerRow).getByRole("button", { name: /sys/i }));
    fireEvent.click(within(providerRow).getByRole("button", { name: "Edit" }));
    const drawer = await screen.findByRole("dialog", { name: "Edit provider" });

    const select = within(drawer).getByLabelText("Model type") as HTMLSelectElement;
    expect(select.value).toBe("systemone");
    expect([...select.options].map((o) => o.value)).toContain("systemone");
  });

  it("creates a no-credential provider with credential_ids [0]", async () => {
    renderPage();
    await screen.findByTestId("provider-row-openai");
    fireEvent.click(screen.getByRole("button", { name: "New provider" }));
    const drawer = await screen.findByRole("dialog", { name: "New provider" });
    fireEvent.change(within(drawer).getByTestId("provider-input"), { target: { value: "local-prov" } });
    fireEvent.change(within(drawer).getByLabelText("Endpoint"), { target: { value: "http://local/v1" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add model" }));
    fireEvent.change(within(drawer).getByTestId("manual-model-id"), { target: { value: "local-model" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add" }));
    await within(drawer).findByTestId("provider-credential-none");
    fireEvent.click(within(drawer).getByTestId("provider-credential-none"));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      const calls = apiCalls("/admin/provider-model-groups", "POST");
      expect(calls).toHaveLength(1);
      expect(calls[0]).toMatchObject({
        provider: "local-prov",
        model_id: "local-model",
        credential_ids: [0],
      });
    });
    expect(
      vi.mocked(api).mock.calls.filter(([p]) => String(p).includes("/variants")),
    ).toHaveLength(0);
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "New provider" })).toBeNull();
    });
  });

  it("batches provider rename, endpoint, and model type updates when editing", async () => {
    renderPage();
    await expandProvider();
    const providerRow = screen.getByTestId("provider-row-openai");
    fireEvent.click(within(providerRow).getByRole("button", { name: "Edit" }));
    const drawer = await screen.findByRole("dialog", { name: "Edit provider" });

    fireEvent.change(within(drawer).getByTestId("provider-input"), { target: { value: "renamed" } });
    fireEvent.change(within(drawer).getByLabelText("Endpoint"), { target: { value: "http://renamed/v1" } });
    fireEvent.change(within(drawer).getByLabelText("Model type"), { target: { value: "anthropic-messages" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      for (const id of [10, 11, 12]) {
        expect(apiCalls("/admin/provider-models/" + id, "PUT")).toEqual([
          { provider: "renamed" },
          { url: "http://renamed/v1" },
        ]);
      }
      expect(apiCalls("/admin/provider-model-groups/10", "PUT")).toEqual([{ model_type: "anthropic-messages" }]);
      expect(apiCalls("/admin/provider-model-groups/12", "PUT")).toEqual([{ model_type: "anthropic-messages" }]);
    });
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "Edit provider" })).toBeNull();
    });
  });

  it("splits mixed no-credential and real credentials when adding a model while editing", async () => {
    renderPage();
    await expandProvider();
    const providerRow = screen.getByTestId("provider-row-openai");
    fireEvent.click(within(providerRow).getByRole("button", { name: "Edit" }));
    const drawer = await screen.findByRole("dialog", { name: "Edit provider" });

    await within(drawer).findByTestId("provider-credential-none");
    fireEvent.click(within(drawer).getByTestId("provider-credential-none"));
    fireEvent.click(within(drawer).getByRole("button", { name: "Add model" }));
    fireEvent.change(within(drawer).getByTestId("manual-model-id"), { target: { value: "gpt-new" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add" }));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      const calls = apiCalls("/admin/provider-model-groups", "POST");
      expect(calls).toHaveLength(1);
      expect(calls[0]).toMatchObject({
        provider: "openai",
        model_id: "gpt-new",
        credential_ids: [1, 2],
      });
      expect(calls[0].credential_ids).not.toContain(0);
    });
    await waitFor(() => {
      expect(apiCalls("/admin/provider-model-groups/1000/variants", "POST")).toEqual([{ credential_id: 0 }]);
    });
    expect(apiCalls("/admin/provider-model-groups/10/variants", "POST")).toEqual([{ credential_id: 0 }]);
    expect(apiCalls("/admin/provider-model-groups/12/variants", "POST")).toEqual([{ credential_id: 0 }]);
  });

  it("shows batch failures via toast and closes the drawer", async () => {
    installApi(baseModels, [], { failCreateGroup: "group create failed" });
    renderPage();
    await screen.findByTestId("provider-row-openai");
    fireEvent.click(screen.getByRole("button", { name: "New provider" }));
    const drawer = await screen.findByRole("dialog", { name: "New provider" });
    fireEvent.change(within(drawer).getByTestId("provider-input"), { target: { value: "new-prov" } });
    fireEvent.change(within(drawer).getByLabelText("Endpoint"), { target: { value: "http://new/v1" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add model" }));
    fireEvent.change(within(drawer).getByTestId("manual-model-id"), { target: { value: "new-model" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add" }));
    await within(drawer).findByTestId("provider-credential-1");
    fireEvent.click(within(drawer).getByTestId("provider-credential-1"));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));

    const message = "1 of 1 operations failed: group create failed";
    await waitFor(() => {
      expect(screen.getByText(message)).toBeTruthy();
      expect(screen.queryByRole("dialog", { name: "New provider" })).toBeNull();
    });
  });

  it("keeps the batch failure toast visible after a successful rename unmounts the drawer", async () => {
    installApi(baseModels, [], { failCreateGroup: "group create failed" });
    renderPage();
    await expandProvider();
    const providerRow = screen.getByTestId("provider-row-openai");
    fireEvent.click(within(providerRow).getByRole("button", { name: "Edit" }));
    const drawer = await screen.findByRole("dialog", { name: "Edit provider" });
    fireEvent.change(within(drawer).getByTestId("provider-input"), { target: { value: "renamed" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add model" }));
    fireEvent.change(within(drawer).getByTestId("manual-model-id"), { target: { value: "gpt-new" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add" }));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));

    const message = "1 of 4 operations failed: group create failed";
    await waitFor(() => {
      expect(screen.getAllByText(message).length).toBeGreaterThan(0);
    });
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "Edit provider" })).toBeNull();
    });
    expect(screen.getByText(message)).toBeTruthy();
  });

  it("deletes the newly created group when the mixed-credential variant post fails", async () => {
    installApi(baseModels, [], { failVariantPost: { 1000: "variant create failed" } });
    renderPage();
    await expandProvider();
    const providerRow = screen.getByTestId("provider-row-openai");
    fireEvent.click(within(providerRow).getByRole("button", { name: "Edit" }));
    const drawer = await screen.findByRole("dialog", { name: "Edit provider" });

    await within(drawer).findByTestId("provider-credential-none");
    fireEvent.click(within(drawer).getByTestId("provider-credential-none"));
    fireEvent.click(within(drawer).getByRole("button", { name: "Add model" }));
    fireEvent.change(within(drawer).getByTestId("manual-model-id"), { target: { value: "gpt-new" } });
    fireEvent.click(within(drawer).getByRole("button", { name: "Add" }));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));

    const message = "1 of 3 operations failed: variant create failed";
    await waitFor(() => {
      const createCalls = apiCalls("/admin/provider-model-groups", "POST");
      expect(createCalls).toHaveLength(1);
      expect(createCalls[0]).toMatchObject({ model_id: "gpt-new", credential_ids: [1, 2] });
      expect(apiCalls("/admin/provider-model-groups/1000/variants", "POST")).toEqual([{ credential_id: 0 }]);
      const groupDeletes = vi
        .mocked(api)
        .mock.calls.filter(
          ([p, init]) =>
            /^\/admin\/provider-model-groups\/\d+$/.test(String(p)) && (init?.method ?? "GET") === "DELETE",
        )
        .map(([p]) => p);
      expect(groupDeletes).toEqual(["/admin/provider-model-groups/1000"]);
      expect(screen.getByText(message)).toBeTruthy();
      expect(screen.queryByRole("dialog", { name: "Edit provider" })).toBeNull();
    });
  });

  it("closes on partial failure and rebuilds provider state from server data when reopened", async () => {
    installApi(baseModels, [], { failVariantPost: { 10: "variant conflict" }, applyVariantPosts: true });
    renderPage();
    await expandProvider();
    const providerRow = screen.getByTestId("provider-row-openai");
    fireEvent.click(within(providerRow).getByRole("button", { name: "Edit" }));
    const drawer = await screen.findByRole("dialog", { name: "Edit provider" });

    await within(drawer).findByTestId("provider-credential-2");
    fireEvent.click(within(drawer).getByTestId("provider-credential-2"));
    fireEvent.click(within(drawer).getByTestId("provider-credential-3"));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));

    const message = "1 of 3 operations failed: variant conflict";
    await waitFor(() => {
      expect(screen.getByText(message)).toBeTruthy();
      expect(screen.queryByRole("dialog", { name: "Edit provider" })).toBeNull();
    });

    fireEvent.click(within(providerRow).getByRole("button", { name: "Edit" }));
    const reopened = await screen.findByRole("dialog", { name: "Edit provider" });
    await within(reopened).findByTestId("provider-credential-1");
    expect((within(reopened).getByTestId("provider-credential-1") as HTMLInputElement).checked).toBe(true);
    expect((within(reopened).getByTestId("provider-credential-2") as HTMLInputElement).checked).toBe(false);
    expect((within(reopened).getByTestId("provider-credential-3") as HTMLInputElement).checked).toBe(true);
    expect(within(reopened).getByTestId("existing-model-gpt-4o").textContent).toContain("1 variant(s)");
    expect(within(reopened).getByTestId("existing-model-gpt-mini").textContent).toContain("2 variant(s)");
  });

  it("does not rewrite the provider when an untrimmed legacy name is saved unchanged", async () => {
    installApi(baseModels.map((m) => ({ ...m, provider: " openai " })));
    renderPage();
    const providerRow = await waitFor(() => {
      const row = document.querySelector('[data-testid="provider-row- openai "]');
      if (!row) throw new Error("provider row missing");
      return row as HTMLElement;
    });
    fireEvent.click(within(providerRow).getByRole("button", { name: "Edit" }));
    const drawer = await screen.findByRole("dialog", { name: "Edit provider" });
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "Edit provider" })).toBeNull();
    });
    expect(apiCalls("/admin/provider-models/10", "PUT")).toHaveLength(0);
    expect(apiCalls("/admin/provider-models/11", "PUT")).toHaveLength(0);
    expect(apiCalls("/admin/provider-models/12", "PUT")).toHaveLength(0);
  });
});
