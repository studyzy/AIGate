// 本环境 NODE_ENV=production 会加载 React 生产构建，@testing-library/react 的 act 不可用。
// vi.hoisted 先于所有 import 执行，把 React 切到 development 构建；用例结束后还原。
const ORIGINAL_NODE_ENV = vi.hoisted(() => {
  const original = process.env.NODE_ENV;
  process.env.NODE_ENV = "development";
  return original;
});

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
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
    model_type: "openai-completions",
    billing_mode: "per_token",
    custom_http_headers: null,
    compat_options: {},
    quota_day: -1,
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

function installApi(models: ProviderModel[] = baseModels, prices: unknown[] = []) {
  vi.mocked(api).mockImplementation((path: string, init?: RequestInit) => {
    const method = init?.method ?? "GET";
    if (path === "/admin/provider-models" && method === "GET") return Promise.resolve({ models });
    if (path === "/admin/credentials" && method === "GET") return Promise.resolve({ credentials });
    if (path === "/admin/provider-models/12/prices" && method === "GET") return Promise.resolve({ prices });
    return Promise.resolve({});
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
    const addSelect = document.querySelector('[data-testid^="add-variant-credential-"]') as HTMLSelectElement;
    expect(addSelect).toBeTruthy();
    const optionLabels = [...addSelect.options].map((o) => o.textContent);
    expect(optionLabels).toEqual(["cred-three", "No credential (local, no auth)"]);
    fireEvent.change(addSelect, { target: { value: "3" } });
    fireEvent.click(screen.getByRole("button", { name: "Add credential variant" }));
    await waitFor(() => {
      expect(apiCalls("/admin/provider-model-groups/10/variants", "POST")).toEqual([{ credential_id: 3 }]);
    });

    // 编辑单条变体只走行级 PUT。
    fireEvent.click(within(screen.getByTestId("variant-row-11")).getByRole("button", { name: "Edit" }));
    const variantDrawer = await screen.findByRole("dialog", { name: "Edit credential variant" });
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

  it("uses model-group endpoints in the price drawer", async () => {
    const price = {
      id: 99,
      provider_model_id: 12,
      currency: "USD",
      effective_at: "2026-01-01T00:00:00Z",
      peak_hours: "{}",
      peak_input_hit_micros: 0,
      peak_input_miss_micros: 0,
      peak_output_micros: 0,
      offpeak_input_hit_micros: 0,
      offpeak_input_miss_micros: 0,
      offpeak_output_micros: 0,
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

    fireEvent.click(await within(drawer).findByRole("button", { name: "Add price" }));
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
});
