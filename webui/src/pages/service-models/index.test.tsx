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

import type {
  ProviderModel,
  RouterStrategy,
  ServiceModel,
  ServiceModelPreview,
  ServiceModelTarget,
} from "@/api/types";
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

let SERVICE_MODELS: ServiceModel[] = [];

const UPSTREAM: ProviderModel = {
  id: 9,
  provider: "openai",
  model_id: "gpt-4o-2024",
  model_name: "GPT-4o snapshot",
  url: "https://api.openai.com/v1",
  credential_id: 1,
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

// 策略按名字排序下发（cost-based 在前，simple-shuffle 不在首位）：
// 默认策略必须显式选中 simple-shuffle，而不是无脑取第一个。
const STRATEGIES: RouterStrategy[] = [
  {
    name: "cost-based",
    title: "Cost-based routing",
    description: "",
    fields: [],
  },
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
  {
    name: "simple-shuffle",
    title: "Weighted shuffle",
    description: "",
    fields: [
      { key: "weights", type: "json", title: "Weights", default: {} },
      // 未知 json key 仍走文本域：保证通用 json 编辑能力不随 weights 可视化而丢失。
      { key: "preferences", type: "json", title: "Preferences", default: {} },
      { key: "default_weight", type: "int", title: "Default weight", default: 1, min: 1, max: 10000 },
    ],
  },
];

let TARGETS: ServiceModelTarget[] = [];
let UPSTREAMS: ProviderModel[] = [];
// TARGETS_PENDING 时 /targets 永不 resolve（模拟加载中）；TARGETS_ERROR 时 GET /targets 拒绝（模拟失败）。
let TARGETS_PENDING = false;
let TARGETS_ERROR = false;
let PREVIEW_RESULT: ServiceModelPreview = {
  service_model_id: 5,
  strategy: "decision",
  provider_model_id: 9,
  model_id: "gpt-4o-2024",
  model_name: "GPT-4o snapshot",
  cause: "decision_pick",
};

// DECISION_UPSTREAM 是决策协议的上游行：决策模型下拉只列决策协议，普通 #9 选不到。
const DECISION_UPSTREAM: ProviderModel = {
  ...UPSTREAM,
  id: 21,
  model_id: "decider",
  model_name: "Decision Judge",
  credential_id: 0,
  protocol_type: "openai-decisions",
};

vi.mock("@/lib/api", () => ({
  api: vi.fn((path: string, init?: { method?: string; body?: string }) => {
    const url = String(path).split("?")[0];
    if (url === "/admin/service-models" && !init?.method) {
      return Promise.resolve({ service_models: SERVICE_MODELS });
    }
    if (url === "/admin/service-models" && init?.method === "POST") {
      return Promise.resolve({ id: 77 });
    }
    if (url === "/admin/service-models/strategies") return Promise.resolve({ strategies: STRATEGIES });
    if (url === "/admin/provider-models") return Promise.resolve({ models: UPSTREAMS });
    if (url === "/admin/credentials") {
      return Promise.resolve({ credentials: [{ id: 1, name: "cred-one" }] });
    }
    if (url === "/admin/service-models/5/targets" && !init?.method) {
      if (TARGETS_ERROR) return Promise.reject(new Error("targets exploded"));
      if (TARGETS_PENDING) return new Promise(() => {});
      return Promise.resolve({ targets: TARGETS });
    }
    if (url === "/admin/service-models/5/preview" && init?.method === "POST") {
      return Promise.resolve(PREVIEW_RESULT);
    }
    return Promise.resolve({});
  }),
}));

/** callBodies 取所有命中 path/method 的请求体。 */
function callBodies(path: string, method: string): Record<string, unknown>[] {
  return vi
    .mocked(api)
    .mock.calls.filter(([p, init]) => String(p) === path && init?.method === method)
    .map(([, init]) => JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>);
}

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
  return callBodies("/admin/service-models/5/targets/" + targetID, "PUT");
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

async function openRouting() {
  fireEvent.click(await screen.findByRole("button", { name: "Routing settings" }));
  return screen.findByRole("dialog", { name: /Routing settings/ });
}

/**
 * pickDecisionModel 选中决策模型下拉里的某个上游。
 * 下拉选项来自 /admin/provider-models 的异步查询，必须先等选项出现再 change。
 */
async function pickDecisionModel(scope: ReturnType<typeof within>, value: string) {
  const select = scope.getByTestId("strategy-field-decision_model_id") as HTMLSelectElement;
  await waitFor(() => expect(select.querySelector('option[value="' + value + '"]')).toBeTruthy());
  fireEvent.change(select, { target: { value } });
}

describe("service model page", () => {
  afterAll(() => {
    process.env.NODE_ENV = ORIGINAL_NODE_ENV;
  });

  beforeEach(() => {
    setLang("en");
    SERVICE_MODELS = [SERVICE_MODEL];
    UPSTREAMS = [UPSTREAM, DECISION_UPSTREAM];
    TARGETS_PENDING = false;
    TARGETS_ERROR = false;
    TARGETS = [
      {
        id: 21,
        service_model_id: 5,
        provider_model_id: 9,
        scope: "global",
        scope_id: 0,
        priority: 0,
        enabled: true,
        auto_created: false,
        created_at: "",
        updated_at: "",
      },
    ];
    vi.mocked(api).mockClear();
  });

  it("offers routing settings, preview, edit and delete in that order", async () => {
    renderPage();
    await screen.findByText("GPT-4o");
    const buttons = screen
      .getAllByRole("button")
      .map((b) => b.textContent?.trim())
      .filter((name): name is string => !!name);
    const order = ["Routing settings", "Preview", "Edit", "Delete"].map((name) => buttons.indexOf(name));
    expect(order.every((idx) => idx >= 0)).toBe(true);
    expect([...order].sort((a, b) => a - b)).toEqual(order);
  });

  it("shows only basic info and capabilities in the edit drawer", async () => {
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "Edit" }));
    const dialog = await screen.findByRole("dialog", { name: "Edit model service" });

    expect(within(dialog).getByTestId("service-model-name")).toBeTruthy();
    expect(within(dialog).getByTestId("service-model-display-name")).toBeTruthy();
    expect(within(dialog).getByTestId("service-model-capabilities")).toBeTruthy();
    expect(within(dialog).queryByTestId("service-model-strategy")).toBeNull();
    expect(within(dialog).queryByTestId("service-model-required-hint")).toBeNull();
    expect(within(dialog).queryByTestId(/^strategy-field-/)).toBeNull();
    expect(within(dialog).queryByTestId("new-target-add")).toBeNull();

    fireEvent.change(within(dialog).getByTestId("service-model-name"), { target: { value: "renamed" } });
    fireEvent.click(within(dialog).getByTestId("service-model-save"));
    await waitFor(() => {
      const puts = callBodies("/admin/service-models/5", "PUT");
      expect(puts).toHaveLength(1);
      const body = puts[0] as Record<string, unknown>;
      expect(body.name).toBe("renamed");
      // 编辑抽屉只管模型自身信息与能力：不能携带策略字段覆盖路由配置。
      expect(body).not.toHaveProperty("routing_strategy");
      expect(body).not.toHaveProperty("routing_strategy_args");
    });
  });

  it("blocks saving until every required strategy field is filled", async () => {
    renderPage();
    const dialog = await openNewDrawer();
    fireEvent.change(within(dialog).getByTestId("service-model-strategy"), { target: { value: "decision" } });

    const name = within(dialog).getByTestId("service-model-name");
    fireEvent.change(name, { target: { value: "gpt-4o-mini" } });
    const save = within(dialog).getByTestId("service-model-save") as HTMLButtonElement;

    // 名字填了但 decision_model_id 仍是默认 0：Save 必须挡住（否则后端必然 400）。
    expect(save.disabled).toBe(true);
    expect(within(dialog).getByTestId("service-model-required-hint").textContent).toContain("Decision model");

    await pickDecisionModel(within(dialog), String(DECISION_UPSTREAM.id));
    await waitFor(() => expect(save.disabled).toBe(false));
    expect(within(dialog).queryByTestId("service-model-required-hint")).toBeNull();
  });

  it("accepts 128K shorthand for the declared capability limits", async () => {
    renderPage();
    const dialog = await openNewDrawer();
    fireEvent.change(within(dialog).getByTestId("service-model-strategy"), { target: { value: "decision" } });

    const context = within(dialog).getByTestId("service-model-context-window") as HTMLInputElement;
    // 受控输入保留用户键入的原文，简写才有机会敲完。
    fireEvent.change(context, { target: { value: "128K" } });
    expect(context.value).toBe("128K");
    fireEvent.change(within(dialog).getByTestId("service-model-max-output-tokens"), { target: { value: "8K" } });
    fireEvent.change(within(dialog).getByTestId("service-model-name"), { target: { value: "svc" } });
    await pickDecisionModel(within(dialog), String(DECISION_UPSTREAM.id));
    fireEvent.click(within(dialog).getByTestId("service-model-save"));

    await waitFor(() => {
      const body = callBodies("/admin/service-models", "POST")[0] as
        | { context_window: number; max_output_tokens: number }
        | undefined;
      expect(body).toBeTruthy();
      expect(body?.context_window).toBe(128000);
      expect(body?.max_output_tokens).toBe(8000);
    });
  });

  it("rejects an invalid token value and keeps Save disabled", async () => {
    renderPage();
    const dialog = await openNewDrawer();
    fireEvent.change(within(dialog).getByTestId("service-model-strategy"), { target: { value: "decision" } });

    fireEvent.change(within(dialog).getByTestId("service-model-name"), { target: { value: "svc" } });
    await pickDecisionModel(within(dialog), String(DECISION_UPSTREAM.id));
    const save = within(dialog).getByTestId("service-model-save") as HTMLButtonElement;
    await waitFor(() => expect(save.disabled).toBe(false));

    fireEvent.change(within(dialog).getByTestId("service-model-context-window"), { target: { value: "abc" } });
    expect(within(dialog).getByText(/Enter a non-negative integer/)).toBeTruthy();
    expect(save.disabled).toBe(true);
  });

  it("defaults a new model service to simple-shuffle and submits json fields as objects", async () => {
    renderPage();
    const dialog = await openNewDrawer();

    // 策略数组按名字排序，cost-based 在首位；默认必须仍是 simple-shuffle。
    const strategy = within(dialog).getByTestId("service-model-strategy") as HTMLSelectElement;
    expect(strategy.value).toBe("simple-shuffle");

    // 未知 json key 回落到文本域：没有行编辑器的复合配置仍可手写 JSON。
    const preferences = within(dialog).getByTestId("strategy-field-preferences") as HTMLTextAreaElement;
    expect(preferences.tagName).toBe("TEXTAREA");
    expect(preferences.value).toBe("{}");

    fireEvent.change(within(dialog).getByTestId("service-model-name"), { target: { value: "svc-shuffle" } });
    fireEvent.change(preferences, { target: { value: '{"12":3}' } });
    fireEvent.change(within(dialog).getByTestId("strategy-field-default_weight"), { target: { value: "2" } });
    fireEvent.click(within(dialog).getByTestId("service-model-save"));

    await waitFor(() => {
      const body = callBodies("/admin/service-models", "POST")[0] as
        | { routing_strategy: string; routing_strategy_args: string }
        | undefined;
      expect(body).toBeTruthy();
      expect(body?.routing_strategy).toBe("simple-shuffle");
      expect(JSON.parse(body?.routing_strategy_args ?? "{}")).toMatchObject({
        preferences: { "12": 3 },
        default_weight: 2,
      });
    });
  });

  it("serializes weight rows to a provider_model_id object", async () => {
    renderPage();
    const dialog = await openNewDrawer();
    fireEvent.change(within(dialog).getByTestId("service-model-name"), { target: { value: "svc-weights" } });

    // weights 是行编辑器：下拉选上游、权重写整数，不再手写 JSON。
    fireEvent.click(within(dialog).getByTestId("weights-add"));
    const provider = (await within(dialog).findByTestId("weights-provider-0")) as HTMLSelectElement;
    await waitFor(() => expect(provider.querySelector('option[value="9"]')).toBeTruthy());
    fireEvent.change(provider, { target: { value: "9" } });
    fireEvent.change(within(dialog).getByTestId("weights-value-0"), { target: { value: "3" } });
    fireEvent.click(within(dialog).getByTestId("service-model-save"));

    await waitFor(() => {
      const body = callBodies("/admin/service-models", "POST")[0] as
        | { routing_strategy_args: string }
        | undefined;
      expect(body).toBeTruthy();
      expect(JSON.parse(body?.routing_strategy_args ?? "{}")).toMatchObject({ weights: { "9": 3 } });
      // 权重必须是数字而不是字符串，后端按整数解析。
      const weights = (JSON.parse(body?.routing_strategy_args ?? "{}") as { weights: Record<string, unknown> })
        .weights;
      expect(typeof weights["9"]).toBe("number");
    });
  });

  it("drops an empty weight row from the submitted object", async () => {
    renderPage();
    const dialog = await openNewDrawer();
    fireEvent.change(within(dialog).getByTestId("service-model-name"), { target: { value: "svc-weights-empty" } });
    // 只点新增、不选上游：这一行不能变成 "0": 0 这类脏数据。
    fireEvent.click(within(dialog).getByTestId("weights-add"));
    fireEvent.click(within(dialog).getByTestId("service-model-save"));

    await waitFor(() => {
      const body = callBodies("/admin/service-models", "POST")[0] as
        | { routing_strategy_args: string }
        | undefined;
      expect(body).toBeTruthy();
      expect(JSON.parse(body?.routing_strategy_args ?? "{}")).toMatchObject({ weights: {} });
    });
  });

  it("saves routing strategy and args from the routing drawer", async () => {
    SERVICE_MODELS = [
      {
        ...SERVICE_MODEL,
        routing_strategy: "simple-shuffle",
        routing_strategy_args: '{"weights":{"12":3},"default_weight":2}',
      },
    ];
    renderPage();
    const dialog = await openRouting();

    fireEvent.change(within(dialog).getByTestId("service-model-strategy"), { target: { value: "decision" } });
    // decision_model_id 必填：缺它时 Save 必须挡住。
    const save = within(dialog).getByTestId("service-model-save") as HTMLButtonElement;
    expect(save.disabled).toBe(true);
    expect(within(dialog).getByTestId("service-model-required-hint").textContent).toContain("Decision model");

    await pickDecisionModel(within(dialog), String(DECISION_UPSTREAM.id));
    await waitFor(() => expect(save.disabled).toBe(false));
    fireEvent.click(save);

    await waitFor(() => {
      const puts = callBodies("/admin/service-models/5", "PUT");
      expect(puts).toHaveLength(1);
      const body = puts[0] as { routing_strategy: string; routing_strategy_args: string };
      expect(body.routing_strategy).toBe("decision");
      expect(JSON.parse(body.routing_strategy_args)).toMatchObject({ decision_model_id: DECISION_UPSTREAM.id });
    });
  });

  it("parses saved weights into rows and PUTs them back as objects", async () => {
    SERVICE_MODELS = [
      {
        ...SERVICE_MODEL,
        routing_strategy: "simple-shuffle",
        routing_strategy_args: '{"weights":{"12":3},"default_weight":2}',
      },
    ];
    renderPage();
    const dialog = await openRouting();

    // 已保存的 weights 回填成一行：上游 #12、权重 3。
    const provider = (await within(dialog).findByTestId("weights-provider-0")) as HTMLSelectElement;
    expect(provider.value).toBe("12");
    // 上游清单里没有 #12（不存在或已删）时仍保留该行，保存不会悄悄丢权重。
    expect(provider.querySelector('option[value="12"]')).toBeTruthy();
    expect((within(dialog).getByTestId("weights-value-0") as HTMLInputElement).value).toBe("3");
    expect((within(dialog).getByTestId("strategy-field-default_weight") as HTMLInputElement).value).toBe("2");

    fireEvent.change(within(dialog).getByTestId("weights-value-0"), { target: { value: "5" } });
    // 再加一行：第二轮 change 在 rerender 之后重新取输入框。
    fireEvent.click(within(dialog).getByTestId("weights-add"));
    await waitFor(() => expect(within(dialog).getByTestId("weights-provider-1")).toBeTruthy());
    fireEvent.change(within(dialog).getByTestId("weights-provider-1"), { target: { value: "9" } });
    fireEvent.change(within(dialog).getByTestId("weights-value-1"), { target: { value: "2" } });
    fireEvent.change(within(dialog).getByTestId("strategy-field-default_weight"), { target: { value: "3" } });
    fireEvent.click(within(dialog).getByTestId("service-model-save"));

    await waitFor(() => {
      const puts = callBodies("/admin/service-models/5", "PUT");
      expect(puts).toHaveLength(1);
      const body = puts[0] as { routing_strategy: string; routing_strategy_args: string };
      expect(body.routing_strategy).toBe("simple-shuffle");
      // 未知 json key preferences 仍在 args 里；只校验 weights 与 default_weight。
      expect(JSON.parse(body.routing_strategy_args)).toMatchObject({
        weights: { "12": 5, "9": 2 },
        default_weight: 3,
      });
    });
  });

  it("removes a weight row and keeps the rest", async () => {
    SERVICE_MODELS = [
      {
        ...SERVICE_MODEL,
        routing_strategy: "simple-shuffle",
        routing_strategy_args: '{"weights":{"12":3,"9":1},"default_weight":2}',
      },
    ];
    renderPage();
    const dialog = await openRouting();
    await within(dialog).findByTestId("weights-provider-0");

    // 行按 provider_model_id 升序回显：第 0 行是 #9，删它留 #12（删权重最小的那条）。
    expect((within(dialog).getByTestId("weights-provider-0") as HTMLSelectElement).value).toBe("9");
    fireEvent.click(within(dialog).getByTestId("weights-remove-0"));
    fireEvent.click(within(dialog).getByTestId("service-model-save"));

    await waitFor(() => {
      const puts = callBodies("/admin/service-models/5", "PUT");
      expect(puts).toHaveLength(1);
      const body = puts[0] as { routing_strategy_args: string };
      expect(JSON.parse(body.routing_strategy_args)).toMatchObject({ weights: { "12": 3 } });
    });
  });

  it("lists only decision-protocol rows in the decision model picker", async () => {
    UPSTREAMS = [
      UPSTREAM,
      { ...UPSTREAM, id: 21, model_id: "decider", model_name: "Decision Judge", credential_id: 0, protocol_type: "openai-decisions" },
      { ...UPSTREAM, id: 22, model_id: "sysone", model_name: "System One", credential_id: 1, protocol_type: "systemone" },
      { ...UPSTREAM, id: 23, model_id: "resp", model_name: "Responses", credential_id: 1, protocol_type: "openai-responses" },
    ];
    renderPage();
    const dialog = await openNewDrawer();
    fireEvent.change(within(dialog).getByTestId("service-model-strategy"), { target: { value: "decision" } });
    fireEvent.change(within(dialog).getByTestId("service-model-name"), { target: { value: "svc-decision" } });

    const select = (await within(dialog).findByTestId("strategy-field-decision_model_id")) as HTMLSelectElement;
    expect(select.tagName).toBe("SELECT");
    // 只有两种决策协议（openai-decisions / systemone）的行入选；普通 chat 与 responses 不出现。
    await waitFor(() => {
      const values = Array.from(select.options)
        .map((o) => o.value)
        .filter((v) => v !== "");
      expect(values).toEqual(expect.arrayContaining(["21", "22"]));
      expect(values).toHaveLength(2);
    });
    expect(select.querySelector('option[value="9"]')).toBeNull();
    expect(select.querySelector('option[value="23"]')).toBeNull();

    fireEvent.change(select, { target: { value: "21" } });
    fireEvent.click(within(dialog).getByTestId("service-model-save"));

    await waitFor(() => {
      const body = callBodies("/admin/service-models", "POST")[0] as
        | { routing_strategy: string; routing_strategy_args: string }
        | undefined;
      expect(body).toBeTruthy();
      expect(body?.routing_strategy).toBe("decision");
      expect(JSON.parse(body?.routing_strategy_args ?? "{}")).toMatchObject({ decision_model_id: 21 });
    });
  });

  it("explains an empty decision model list and keeps Save blocked", async () => {
    UPSTREAMS = [UPSTREAM];
    renderPage();
    const dialog = await openNewDrawer();
    fireEvent.change(within(dialog).getByTestId("service-model-strategy"), { target: { value: "decision" } });
    fireEvent.change(within(dialog).getByTestId("service-model-name"), { target: { value: "svc-no-decision" } });

    expect(await within(dialog).findByTestId("decision-model-empty")).toBeTruthy();
    const select = within(dialog).getByTestId("strategy-field-decision_model_id") as HTMLSelectElement;
    expect(Array.from(select.options).map((o) => o.value)).toEqual([""]);
    expect((within(dialog).getByTestId("service-model-save") as HTMLButtonElement).disabled).toBe(true);
  });

  it("shows the credential name on upstream candidates and target rows", async () => {
    renderPage();
    const dialog = await openRouting();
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

  it("marks auto-created targets and creates targets without a weight", async () => {
    TARGETS = [{ ...TARGETS[0], id: 24, auto_created: true }];
    renderPage();
    const dialog = await openRouting();

    await waitFor(() => {
      expect(within(dialog).getByTestId("target-auto-24").textContent).toBe("Auto");
    });

    const select = (await within(dialog).findByTestId("new-target-provider")) as HTMLSelectElement;
    await waitFor(() => expect(select.querySelector('option[value="9"]')).toBeTruthy());
    fireEvent.change(select, { target: { value: "9" } });
    fireEvent.click(within(dialog).getByTestId("new-target-add"));

    await waitFor(() => {
      const calls = callBodies("/admin/service-models/5/targets", "POST");
      expect(calls).toHaveLength(1);
      expect(calls[0]).toEqual({ provider_model_id: 9, scope: "global", scope_id: 0, priority: 0, enabled: true });
      expect(calls[0]).not.toHaveProperty("weight");
    });
  });

  it("does not badge a manually created target", async () => {
    renderPage();
    const dialog = await openRouting();
    await within(dialog).findByTestId("target-provider-9");
    expect(within(dialog).queryByTestId("target-auto-21")).toBeNull();
  });

  it("labels an upstream without a credential as local/no-auth", async () => {
    UPSTREAMS = [{ ...UPSTREAM, id: 10, model_name: "Local model", credential_id: 0 }];
    TARGETS = [{ ...TARGETS[0], id: 22, provider_model_id: 10 }];
    renderPage();
    const dialog = await openRouting();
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
    const dialog = await openRouting();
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
    const dialog = await openRouting();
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
    const dialog = await openRouting();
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
    const dialog = await openRouting();
    const scopeID = (await within(dialog).findByTestId("target-scope-id-21")) as HTMLInputElement;
    expect(scopeID.value).toBe("7");

    // 清空后失焦：空串不是 0，绝不能发出一个必然非法的请求；输入框回滚到真值。
    fireEvent.change(scopeID, { target: { value: "" } });
    fireEvent.blur(scopeID);
    expect(putCalls(21)).toHaveLength(0);
    await waitFor(() => expect(scopeID.value).toBe("7"));
  });

  it("posts the service model first, then each candidate edge draft in order", async () => {
    renderPage();
    const dialog = await openNewDrawer();
    fireEvent.change(within(dialog).getByTestId("service-model-name"), { target: { value: "svc-edges" } });

    // 新建抽屉里的候选边上内存草稿：加两条，分别配作用域与优先级。
    const select = (await within(dialog).findByTestId("new-target-provider")) as HTMLSelectElement;
    await waitFor(() => expect(select.querySelector('option[value="9"]')).toBeTruthy());
    fireEvent.change(select, { target: { value: "9" } });
    fireEvent.change(within(dialog).getByTestId("new-target-scope"), { target: { value: "key" } });
    fireEvent.change(within(dialog).getByTestId("new-target-scope-id"), { target: { value: "7" } });
    fireEvent.change(within(dialog).getByTestId("new-target-priority"), { target: { value: "5" } });
    fireEvent.click(within(dialog).getByTestId("new-target-add"));
    expect(callBodies("/admin/service-models/77/targets", "POST")).toHaveLength(0);

    // 第一条草稿进入列表（testid 与路由抽屉里的行区分）。
    await waitFor(() => expect(within(dialog).getByTestId("new-target-row-0")).toBeTruthy());

    fireEvent.change(select, { target: { value: "9" } });
    fireEvent.change(within(dialog).getByTestId("new-target-priority"), { target: { value: "1" } });
    fireEvent.click(within(dialog).getByTestId("new-target-add"));
    await waitFor(() => expect(within(dialog).getByTestId("new-target-row-1")).toBeTruthy());

    fireEvent.click(within(dialog).getByTestId("service-model-save"));

    await waitFor(() => {
      const posted = callBodies("/admin/service-models", "POST");
      expect(posted).toHaveLength(1);
      const targets = callBodies("/admin/service-models/77/targets", "POST");
      expect(targets).toEqual([
        { provider_model_id: 9, scope: "key", scope_id: 7, priority: 5, enabled: true },
        { provider_model_id: 9, scope: "global", scope_id: 0, priority: 1, enabled: true },
      ]);
    });
    // 创建服务在前，逐条建边在后。
    const order = vi
      .mocked(api)
      .mock.calls.map(([p, init]) => `${init?.method ?? "GET"} ${String(p)}`)
      .filter((entry) => entry.endsWith("/admin/service-models") || entry.includes("/targets"));
    expect(order.indexOf("POST /admin/service-models")).toBeLessThan(
      order.indexOf("POST /admin/service-models/77/targets"),
    );
  });

  it("stops creating edge drafts when a target POST fails and keeps the drawer open", async () => {
    const mocked = vi.mocked(api);
    const original = mocked.getMockImplementation();
    let failing = true;
    mocked.mockImplementation(((path: string, init?: { method?: string; body?: string }) => {
      if (String(path) === "/admin/service-models/77/targets" && init?.method === "POST") {
        const body = JSON.parse(String(init?.body ?? "{}")) as { scope: string };
        // 第二条边（global）先失败：第一条（key 作用域）已成功 POST，重试时不得再发。
        if (failing && body.scope === "global") return Promise.reject(new Error("target exploded"));
      }
      return original?.(path, init);
    }) as never);
    try {
      renderPage();
      const dialog = await openNewDrawer();
      fireEvent.change(within(dialog).getByTestId("service-model-name"), { target: { value: "svc-fail" } });
      const select = (await within(dialog).findByTestId("new-target-provider")) as HTMLSelectElement;
      await waitFor(() => expect(select.querySelector('option[value="9"]')).toBeTruthy());
      // 第一条：key 作用域。第二条：global。
      fireEvent.change(select, { target: { value: "9" } });
      fireEvent.change(within(dialog).getByTestId("new-target-scope"), { target: { value: "key" } });
      fireEvent.change(within(dialog).getByTestId("new-target-scope-id"), { target: { value: "7" } });
      fireEvent.click(within(dialog).getByTestId("new-target-add"));
      await waitFor(() => expect(within(dialog).getByTestId("new-target-row-0")).toBeTruthy());
      fireEvent.change(select, { target: { value: "9" } });
      fireEvent.change(within(dialog).getByTestId("new-target-scope"), { target: { value: "global" } });
      fireEvent.click(within(dialog).getByTestId("new-target-add"));
      await waitFor(() => expect(within(dialog).getByTestId("new-target-row-1")).toBeTruthy());
      fireEvent.click(within(dialog).getByTestId("service-model-save"));

      await waitFor(() => expect(within(dialog).getByText("target exploded")).toBeTruthy());
      // 抽屉不关：用户可重试建边；服务本身已创建，后续保存不应再 POST 服务。
      expect(screen.getByRole("dialog", { name: "New model service" })).toBeTruthy();
      await waitFor(() => {
        expect(callBodies("/admin/service-models/77/targets", "POST")).toHaveLength(2);
      });

      // 修复后用户在抽屉里改了名字：第二次保存必须把改动 PUT 到已建好的服务上，
      // 并且只补发失败的那条边（已成功的第一条不重发）。
      failing = false;
      fireEvent.change(within(dialog).getByTestId("service-model-name"), { target: { value: "svc-fail-edited" } });
      fireEvent.click(within(dialog).getByTestId("service-model-save"));

      await waitFor(() => {
        const puts = callBodies("/admin/service-models/77", "PUT");
        expect(puts).toHaveLength(1);
        expect(puts[0]).toMatchObject({ name: "svc-fail-edited" });
      });
      await waitFor(() => {
        const posts = callBodies("/admin/service-models/77/targets", "POST");
        expect(posts).toHaveLength(3);
        expect(posts.filter((b) => b.scope === "key")).toHaveLength(1);
        expect(posts.filter((b) => b.scope === "global")).toHaveLength(2);
      });
      // 服务只 POST 一次；第二次保存用 PUT 带上改动，不再 POST 服务。
      expect(callBodies("/admin/service-models", "POST")).toHaveLength(1);
    } finally {
      mocked.mockImplementation(original as never);
    }
  });

  it("renders every candidate upstream as its own card after preview", async () => {
    // 两条候选边、两个上游模型：预览图要同时画出它们，且没有任何「选中」样式。
    UPSTREAMS = [
      UPSTREAM,
      { ...UPSTREAM, id: 12, model_id: "gpt-4o-mini", model_name: "GPT-4o mini", credential_id: 1 },
    ];
    TARGETS = [
      TARGETS[0],
      { ...TARGETS[0], id: 22, provider_model_id: 12 },
    ];
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "Preview" }));
    const dialog = await screen.findByRole("dialog", { name: "Preview routing" });

    // 运行前不渲染上游层：还没跑过策略判断，候选卡没有语义。
    expect(within(dialog).queryByTestId("service-model-preview-diagram")).toBeNull();

    fireEvent.click(within(dialog).getByRole("button", { name: "Run preview" }));

    const diagram = await within(dialog).findByTestId("service-model-preview-diagram");
    const cards = within(diagram).getAllByTestId(/^preview-upstream-/);
    expect(cards).toHaveLength(2);
    expect(cards.map((c) => c.getAttribute("data-testid"))).toEqual(
      expect.arrayContaining(["preview-upstream-9", "preview-upstream-12"]),
    );
    // 负载均衡语义：所有候选平等，卡片不得带任何选中标记。
    for (const card of cards) {
      expect(card.className).not.toMatch(/selected|ring-|active/);
      expect(card.getAttribute("aria-selected")).toBeNull();
    }
    expect(cards[0].textContent).toContain("#9");
    expect(cards[1].textContent).toContain("#12");
    // 结果容器仍保留既有 testid 与文本（e2e 断言依赖它们）。
    const result = within(dialog).getByTestId("service-model-preview-result");
    expect(result.textContent).toContain("Decision model routing");
    expect(result.textContent).toContain("#9");
  });

  it("draws the strategy and downstream layers of the preview diagram", async () => {
    // 下游模型带能力摘要；策略参数按字段标题本地化（weights 是简单字段，decision_model_id 是数字）。
    SERVICE_MODELS = [
      {
        ...SERVICE_MODEL,
        context_window: 128000,
        max_output_tokens: 8000,
        supports_image: true,
        effort_levels: ["low", "high"],
      },
    ];
    PREVIEW_RESULT = {
      service_model_id: 5,
      strategy: "simple-shuffle",
      provider_model_id: 9,
      model_id: "gpt-4o-2024",
      model_name: "GPT-4o snapshot",
      cause: "single_candidate",
    };
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "Preview" }));
    const dialog = await screen.findByRole("dialog", { name: "Preview routing" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Run preview" }));

    const diagram = await within(dialog).findByTestId("service-model-preview-diagram");
    // 中间层：策略名走 strategyTitle 本地化。
    expect(within(diagram).getByTestId("preview-strategy").textContent).toContain("Weighted shuffle");
    // 下层：下游模型展示名 + 模型名。
    const downstream = within(diagram).getByTestId("preview-downstream");
    expect(downstream.textContent).toContain("GPT-4o");
    expect(downstream.textContent).toContain("gpt-4o");
    expect(downstream.textContent).toContain("128000");
    // 三层有序：上游卡在策略卡之前、策略卡在下游卡之前。
    const order = Array.from(diagram.querySelectorAll("[data-testid]")).map((el) => el.getAttribute("data-testid"));
    expect(order.indexOf("preview-upstream-9")).toBeLessThan(order.indexOf("preview-strategy"));
    expect(order.indexOf("preview-strategy")).toBeLessThan(order.indexOf("preview-downstream"));
  });

  it("localizes the preview diagram labels in Chinese", async () => {
    setLang("zh-CN");
    PREVIEW_RESULT = {
      service_model_id: 5,
      strategy: "decision",
      provider_model_id: 9,
      model_id: "gpt-4o-2024",
      model_name: "GPT-4o snapshot",
      cause: "decision_pick",
    };
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "预览" }));
    const dialog = await screen.findByRole("dialog", { name: "路由预览" });
    fireEvent.click(within(dialog).getByRole("button", { name: "开始预览" }));

    const diagram = await within(dialog).findByTestId("service-model-preview-diagram");
    expect(within(diagram).getByText("上游候选")).toBeTruthy();
    expect(within(diagram).getByText("路由策略")).toBeTruthy();
    expect(within(diagram).getByText("下游模型")).toBeTruthy();
  });

  it("shows a loading placeholder while candidate upstreams load", async () => {
    TARGETS_PENDING = true;
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "Preview" }));
    const dialog = await screen.findByRole("dialog", { name: "Preview routing" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Run preview" }));

    const diagram = await within(dialog).findByTestId("service-model-preview-diagram");
    // 候选边还没回来：上游层显示加载占位，而不是空白或提前渲染 0 张卡。
    expect(within(diagram).getByTestId("preview-upstream-loading").textContent).toContain(
      "Loading candidate upstreams",
    );
    expect(within(diagram).queryByTestId("preview-upstream-9")).toBeNull();
  });

  it("surfaces a candidate upstream loading error", async () => {
    TARGETS_ERROR = true;
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "Preview" }));
    const dialog = await screen.findByRole("dialog", { name: "Preview routing" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Run preview" }));

    const diagram = await within(dialog).findByTestId("service-model-preview-diagram");
    // 候选边加载失败：错误文案可见，且不是静默空白。
    await waitFor(() =>
      expect(within(diagram).getByTestId("preview-upstream-error").textContent).toContain(
        "Failed to load candidate upstreams",
      ),
    );
    expect(within(diagram).queryByTestId("preview-upstream-9")).toBeNull();
  });

  it("renders the result strategy and does not mix params from a different saved strategy", async () => {
    // 保存的是 simple-shuffle 且带 weights，但预览结果命中的是 decision：
    // 策略层以 result.strategy 为准，参数不能用 simple-shuffle 的 weights。
    SERVICE_MODELS = [
      {
        ...SERVICE_MODEL,
        routing_strategy: "simple-shuffle",
        routing_strategy_args: '{"weights":{"9":3},"default_weight":2}',
      },
    ];
    PREVIEW_RESULT = {
      service_model_id: 5,
      strategy: "decision",
      provider_model_id: 9,
      model_id: "gpt-4o-2024",
      model_name: "GPT-4o snapshot",
      cause: "decision_pick",
    };
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "Preview" }));
    const dialog = await screen.findByRole("dialog", { name: "Preview routing" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Run preview" }));

    const strategy = await within(dialog).findByTestId("preview-strategy");
    expect(strategy.textContent).toContain("Decision model routing");
    expect(strategy.textContent).not.toContain("Weighted shuffle");
    // 不同策略的参数不混入：simple-shuffle 的 weights 不应出现在 decision 策略卡里。
    expect(strategy.textContent).not.toContain('{"9":3}');
    expect(strategy.textContent).toContain("No parameters");
  });

  it("localizes strategy names, descriptions and field labels in Chinese", async () => {
    setLang("zh-CN");
    renderPage();

    // 列表中的策略标签也走 i18n，而不是直接显示路由策略名。
    expect(await screen.findByText("决策模型路由")).toBeTruthy();

    const button = await screen.findByRole("button", { name: "新建模型服务" });
    await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(button);
    const dialog = await screen.findByRole("dialog", { name: "新建模型服务" });

    const select = within(dialog).getByTestId("service-model-strategy") as HTMLSelectElement;
    expect(select.selectedOptions[0]?.textContent).toBe("加权随机");
    expect(
      within(dialog).getByText("按本路由实例配置的权重随机选择候选（routing_strategy_args.weights）。"),
    ).toBeTruthy();
    expect(within(dialog).getByText("权重")).toBeTruthy();
    expect(within(dialog).getByText("默认权重")).toBeTruthy();

    fireEvent.change(select, { target: { value: "decision" } });
    expect(within(dialog).getByText("决策模型")).toBeTruthy();
    expect(
      within(dialog).getByText("由决策模型判断哪个候选最便宜且仍能处理该请求。"),
    ).toBeTruthy();
    expect(within(dialog).getByTestId("service-model-required-hint").textContent).toContain("决策模型");
  });

  it("uses the routing settings title in Chinese", async () => {
    setLang("zh-CN");
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "路由设置" }));
    const dialog = await screen.findByRole("dialog", { name: /路由设置 · gpt-4o/ });
    expect(within(dialog).getByTestId("service-model-strategy")).toBeTruthy();
  });
});
