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

import type { ProviderModel, RouterStrategy, ServiceModel, ServiceModelTarget } from "@/api/types";
import { setLang } from "@/i18n";
import { api } from "@/lib/api";

import { ServiceModelPage } from "./index";

// 只替身网络边界：页面仍走真实的 useQuery / 抽屉 / i18n。
const SERVICE_MODEL: ServiceModel = {
  id: 5,
  name: "gpt-4o",
  name_key: "gpt-4o",
  display_name: "GPT-4o",
  description: "",
  enabled: true,
  routing_strategy: "decision",
  routing_strategy_args: "{}",
  context_window: 0,
  max_output_tokens: 0,
  supports_image: false,
  effort_levels: [],
  created_at: "",
  updated_at: "",
};

const UPSTREAM: ProviderModel = {
  id: 9,
  provider: "openai",
  model_id: "gpt-4o-2024",
  model_name: "GPT-4o snapshot",
  url: "https://api.openai.com/v1",
  credential_id: 1,
  model_type: "openai-completions",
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

// decision 策略的描述表：decision_model_id 是 required 的 model 字段。
const STRATEGIES: RouterStrategy[] = [
  {
    name: "decision",
    title: "Decision model routing",
    description: "",
    fields: [
      { key: "decision_model_id", type: "model", title: "Decision model", required: true },
      { key: "max_candidates", type: "int", title: "Max candidates", default: 8 },
      { key: "short_circuit_enabled", type: "bool", title: "Short circuit", default: true },
    ],
  },
];

let TARGETS: ServiceModelTarget[] = [];
let UPSTREAMS: ProviderModel[] = [];

vi.mock("@/lib/api", () => ({
  api: vi.fn((path: string, init?: { method?: string; body?: string }) => {
    const url = String(path).split("?")[0];
    if (url === "/admin/service-models" && !init?.method) {
      return Promise.resolve({ service_models: [SERVICE_MODEL] });
    }
    if (url === "/admin/service-models/strategies") return Promise.resolve({ strategies: STRATEGIES });
    if (url === "/admin/provider-models") return Promise.resolve({ models: UPSTREAMS });
    if (url === "/admin/credentials") {
      return Promise.resolve({ credentials: [{ id: 1, name: "cred-one" }] });
    }
    if (url === "/admin/service-models/5/targets" && !init?.method) {
      return Promise.resolve({ targets: TARGETS });
    }
    return Promise.resolve({});
  }),
}));

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
        <ServiceModelPage />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

/** putCalls 返回对某条候选边的全部 PUT 请求体。 */
function putCalls(targetID: number): Record<string, unknown>[] {
  return vi
    .mocked(api)
    .mock.calls.filter(
      ([path, init]) =>
        String(path) === "/admin/service-models/5/targets/" + targetID && init?.method === "PUT",
    )
    .map(([, init]) => JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>);
}

/**
 * openNewDrawer 等策略目录就绪后再点新建。
 * 「New model service」在 strategies 加载完成前是禁用的（没有策略就配不出表单），
 * 直接 click 会在禁用态空点一下。
 */
async function openNewDrawer() {
  const button = await screen.findByRole("button", { name: "New model service" });
  await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(button);
  return screen.findByRole("dialog", { name: "New model service" });
}

async function openTargets() {
  fireEvent.click(await screen.findByRole("button", { name: "Upstreams" }));
  return screen.findByRole("dialog", { name: /Candidate upstreams/ });
}

describe("service model page", () => {
  afterAll(() => {
    process.env.NODE_ENV = ORIGINAL_NODE_ENV;
  });

  beforeEach(() => {
    setLang("en");
    vi.mocked(api).mockClear();
    UPSTREAMS = [UPSTREAM];
    TARGETS = [
      {
        id: 21,
        service_model_id: 5,
        provider_model_id: 9,
        scope: "global",
        scope_id: 0,
        priority: 0,
        enabled: true,
        created_at: "",
        updated_at: "",
      },
    ];
  });

  it("blocks saving until every required strategy field is filled", async () => {
    renderPage();
    const dialog = await openNewDrawer();

    const name = within(dialog).getByTestId("service-model-name");
    fireEvent.change(name, { target: { value: "gpt-4o-mini" } });
    const save = within(dialog).getByTestId("service-model-save") as HTMLButtonElement;

    // 名字填了但 decision_model_id 仍是默认 0：Save 必须挡住（否则后端必然 400）。
    expect(save.disabled).toBe(true);
    expect(within(dialog).getByTestId("service-model-required-hint").textContent).toContain("Decision model");

    fireEvent.change(within(dialog).getByTestId("strategy-field-decision_model_id"), { target: { value: "9" } });
    await waitFor(() => expect(save.disabled).toBe(false));
    expect(within(dialog).queryByTestId("service-model-required-hint")).toBeNull();
  });

  it("accepts 128K shorthand for the declared capability limits", async () => {
    renderPage();
    const dialog = await openNewDrawer();

    const context = within(dialog).getByTestId("service-model-context-window") as HTMLInputElement;
    // 受控输入保留用户键入的原文，简写才有机会敲完。
    fireEvent.change(context, { target: { value: "128K" } });
    expect(context.value).toBe("128K");
    fireEvent.change(within(dialog).getByTestId("service-model-max-output-tokens"), { target: { value: "8K" } });
    fireEvent.change(within(dialog).getByTestId("service-model-name"), { target: { value: "svc" } });
    fireEvent.change(within(dialog).getByTestId("strategy-field-decision_model_id"), { target: { value: "9" } });
    fireEvent.click(within(dialog).getByTestId("service-model-save"));

    await waitFor(() => {
      const call = vi
        .mocked(api)
        .mock.calls.find(([path, init]) => path === "/admin/service-models" && init?.method === "POST");
      expect(call).toBeTruthy();
      const body = JSON.parse(String(call?.[1]?.body)) as { context_window: number; max_output_tokens: number };
      expect(body.context_window).toBe(128000);
      expect(body.max_output_tokens).toBe(8000);
    });
  });

  it("rejects an invalid token value and keeps Save disabled", async () => {
    renderPage();
    const dialog = await openNewDrawer();

    fireEvent.change(within(dialog).getByTestId("service-model-name"), { target: { value: "svc" } });
    fireEvent.change(within(dialog).getByTestId("strategy-field-decision_model_id"), { target: { value: "9" } });
    const save = within(dialog).getByTestId("service-model-save") as HTMLButtonElement;
    await waitFor(() => expect(save.disabled).toBe(false));

    fireEvent.change(within(dialog).getByTestId("service-model-context-window"), { target: { value: "abc" } });
    expect(within(dialog).getByText(/Enter a non-negative integer/)).toBeTruthy();
    expect(save.disabled).toBe(true);
  });

  it("shows the credential name on upstream candidates and target rows", async () => {
    renderPage();
    const dialog = await openTargets();
    const select = (await within(dialog).findByTestId("new-target-provider")) as HTMLSelectElement;
    await waitFor(() => {
      expect(select.querySelector('option[value="9"]')?.textContent).toBe("GPT-4o snapshot · cred-one (#9)");
    });
    await waitFor(() => {
      expect(within(dialog).getByTestId("target-provider-9").textContent).toContain(
        "GPT-4o snapshot · cred-one",
      );
    });
  });

  it("labels an upstream without a credential as local/no-auth", async () => {
    UPSTREAMS = [{ ...UPSTREAM, id: 10, model_name: "Local model", credential_id: 0 }];
    TARGETS = [{ ...TARGETS[0], id: 22, provider_model_id: 10 }];
    renderPage();
    const dialog = await openTargets();
    const select = (await within(dialog).findByTestId("new-target-provider")) as HTMLSelectElement;
    await waitFor(() => {
      expect(select.querySelector('option[value="10"]')?.textContent).toBe(
        "Local model · No credential (local, no auth) (#10)",
      );
    });
    await waitFor(() => {
      expect(within(dialog).getByTestId("target-provider-10").textContent).toContain(
        " · No credential (local, no auth)",
      );
    });
  });

  it("omits the credential suffix when the credential is unknown", async () => {
    UPSTREAMS = [{ ...UPSTREAM, id: 11, model_name: "Unknown cred model", credential_id: 99 }];
    TARGETS = [{ ...TARGETS[0], id: 23, provider_model_id: 11 }];
    renderPage();
    const dialog = await openTargets();
    const select = (await within(dialog).findByTestId("new-target-provider")) as HTMLSelectElement;
    await waitFor(() => {
      expect(select.querySelector('option[value="11"]')?.textContent).toBe("Unknown cred model (#11)");
    });
    await waitFor(() => {
      const row = within(dialog).getByTestId("target-provider-11").textContent ?? "";
      expect(row).toContain("Unknown cred model");
      expect(row).not.toContain(" · ");
    });
  });

  it("does not narrow a global edge until a scope id is supplied", async () => {
    renderPage();
    const dialog = await openTargets();
    const scope = (await within(dialog).findByTestId("target-scope-21")) as HTMLSelectElement;
    expect(scope.value).toBe("global");
    // global 边的 scope_id 输入留空（不是 0）。
    expect((within(dialog).getByTestId("target-scope-id-21") as HTMLInputElement).value).toBe("");
    // 没有 ID 时更具体的作用域不可选：只发 { scope } 会被旧的 0 判成非法。
    expect((scope.querySelector('option[value="key"]') as HTMLOptionElement).disabled).toBe(true);

    fireEvent.change(within(dialog).getByTestId("target-scope-id-21"), { target: { value: "42" } });
    expect((scope.querySelector('option[value="key"]') as HTMLOptionElement).disabled).toBe(false);
    fireEvent.change(scope, { target: { value: "key" } });

    // 一次成对 PUT：scope 与 scope_id 同时下发，后端不会用旧 0 兜底。
    await waitFor(() => {
      const bodies = putCalls(21);
      expect(bodies.at(-1)).toEqual({ scope: "key", scope_id: 42 });
    });
  });

  it("writes a numeric field only once when editing ends", async () => {
    renderPage();
    const dialog = await openTargets();
    const priority = (await within(dialog).findByTestId("target-priority-21")) as HTMLInputElement;

    // 逐键输入 "12" 不得产生两次 PUT。
    fireEvent.change(priority, { target: { value: "1" } });
    fireEvent.change(priority, { target: { value: "12" } });
    expect(putCalls(21)).toHaveLength(0);

    fireEvent.blur(priority);
    await waitFor(() => expect(putCalls(21)).toEqual([{ priority: 12 }]));
  });

  it("does not PUT when the scope id box is cleared", async () => {
    TARGETS = [{ ...TARGETS[0], scope: "key", scope_id: 7 }];
    renderPage();
    const dialog = await openTargets();
    const scopeID = (await within(dialog).findByTestId("target-scope-id-21")) as HTMLInputElement;
    expect(scopeID.value).toBe("7");

    // 清空后失焦：空串不是 0，绝不能发出一个必然非法的请求；输入框回滚到真值。
    fireEvent.change(scopeID, { target: { value: "" } });
    fireEvent.blur(scopeID);
    expect(putCalls(21)).toHaveLength(0);
    await waitFor(() => expect(scopeID.value).toBe("7"));
  });
});