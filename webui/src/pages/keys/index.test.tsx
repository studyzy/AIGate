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

import { setLang } from "@/i18n";
import { api } from "@/lib/api";

import { KeysPage } from "./index";

// 只替身网络边界：页面仍走真实的 useQuery / 抽屉 / i18n。
const serviceModels = [
  { id: 2, name: "e2e-chat", enabled: true },
  { id: 4, name: "e2e-vision", enabled: true },
  { id: 9, name: "e2e-old", enabled: false },
];

const binding = (service_model_id: number, name: string) => ({
  service_model_id,
  name,
  name_key: "",
  display_name: "",
  description: "",
  enabled: true,
  context_window: 0,
  max_output_tokens: 0,
  supports_image: false,
  effort_levels: "",
});

const key = (id: number, name: string, bindings: ReturnType<typeof binding>[]) => ({
  id,
  name,
  user_id: 1,
  group_id: 0,
  proxy_token_prefix: "sk-abc",
  max_tokens: 0,
  token_quota_rules: "",
  enabled: true,
  expires_at: null,
  expired_at: null,
  bindings,
  mcp_servers: [],
});

const keys = [
  key(3, "plain-key", [binding(2, "e2e-chat")]),
  // 后端把通配绑定回显成 service_model_id=0、name="*" 的一项。
  key(7, "all-key", [binding(0, "*")]),
];

vi.mock("@/lib/api", () => ({
  api: vi.fn((path: string) => {
    if (path === "/admin/keys") return Promise.resolve({ keys });
    if (path === "/admin/users") return Promise.resolve({ users: [{ id: 1, username: "admin" }] });
    if (path === "/admin/user-groups") return Promise.resolve({ user_groups: [] });
    if (path === "/admin/service-models") return Promise.resolve({ service_models: serviceModels });
    if (path === "/admin/mcp/servers") return Promise.resolve({ mcp_servers: [] });
    return Promise.resolve({});
  }),
}));

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
        <KeysPage />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

async function openEditor(keyName: string) {
  const row = (await screen.findByText(keyName)).closest("tr");
  expect(row).toBeTruthy();
  fireEvent.click(within(row as HTMLElement).getByRole("button", { name: "Edit" }));
  return screen.findByRole("dialog", { name: "Edit key" });
}

function checkbox(testId: string) {
  return screen.getByTestId(testId) as HTMLInputElement;
}

function savedBindings(method: "PUT" | "POST") {
  const call = vi.mocked(api).mock.calls.find(
    ([path, init]) => path.startsWith("/admin/keys") && init?.method === method,
  );
  return (JSON.parse(String(call?.[1]?.body)) as { bindings: { service_model_id: number }[] }).bindings;
}

describe("KeysPage model bindings", () => {
  afterAll(() => {
    process.env.NODE_ENV = ORIGINAL_NODE_ENV;
  });

  beforeEach(() => {
    setLang("en");
    vi.mocked(api).mockClear();
  });

  it("disables and clears other models while all models is checked", async () => {
    renderPage();
    await openEditor("plain-key");

    expect((await screen.findByTestId("binding-model-2")) as HTMLInputElement).toBeTruthy();
    expect(checkbox("binding-model-2").checked).toBe(true);
    fireEvent.click(checkbox("binding-all-models"));

    expect(checkbox("binding-all-models").checked).toBe(true);
    for (const m of serviceModels) {
      expect(checkbox("binding-model-" + m.id).disabled).toBe(true);
      expect(checkbox("binding-model-" + m.id).checked).toBe(false);
    }

    fireEvent.click(checkbox("binding-all-models"));
    expect(checkbox("binding-all-models").checked).toBe(false);
    for (const m of serviceModels) {
      expect(checkbox("binding-model-" + m.id).disabled).toBe(false);
      expect(checkbox("binding-model-" + m.id).checked).toBe(false);
    }
    // 空集合仍表示「不可调用任何模型」。
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => {
      expect(savedBindings("PUT")).toEqual([]);
    });
  });

  it("submits exactly the wildcard binding when all models is checked", async () => {
    renderPage();
    await openEditor("plain-key");

    fireEvent.click(await screen.findByTestId("binding-all-models"));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(savedBindings("PUT")).toEqual([{ service_model_id: 0 }]);
    });
  });

  it("submits the checked model ids", async () => {
    renderPage();
    await openEditor("plain-key");

    fireEvent.click(await screen.findByTestId("binding-model-4"));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(savedBindings("PUT")).toEqual([{ service_model_id: 2 }, { service_model_id: 4 }]);
    });
  });

  it("checks all models when editing a wildcard key", async () => {
    renderPage();
    const drawer = await openEditor("all-key");

    expect((await within(drawer).findByLabelText("All models")) as HTMLInputElement).toBeTruthy();
    expect(checkbox("binding-all-models").checked).toBe(true);
    for (const m of serviceModels) {
      expect(checkbox("binding-model-" + m.id).checked).toBe(false);
      expect(checkbox("binding-model-" + m.id).disabled).toBe(true);
    }
  });

  it("shows all models in the list column for a wildcard key", async () => {
    renderPage();

    const row = (await screen.findByText("all-key")).closest("tr");
    expect(within(row as HTMLElement).getByText("All models")).toBeTruthy();
  });
});
