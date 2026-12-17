// 本环境 NODE_ENV=production 会加载 React 生产构建，@testing-library/react 的 act 不可用。
const ORIGINAL_NODE_ENV = vi.hoisted(() => {
  const original = process.env.NODE_ENV;
  process.env.NODE_ENV = "development";
  return original;
});

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import type { ReactNode } from "react";
import { afterAll, beforeEach, describe, expect, it, vi } from "vitest";

import type { Guardrail, GuardrailRun, GuardrailTemplate } from "@/api/guardrails";
import { setLang } from "@/i18n";
import { api } from "@/lib/api";

import { GuardrailsPage } from "./index";
import { GuardrailList } from "./GuardrailList";
import { RunList } from "./RunList";
import { TestPanel } from "./TestPanel";

// vi.hoisted 让夹具在 vi.mock 工厂执行前就绪，且不在工厂里引用后加载的模块变量。
const FIXTURES = vi.hoisted(() => ({
  guardrail: {
    id: 7,
    name: "pii",
    kind: "keyword",
    enabled: true,
    event_hooks: ["pre_call", "post_call"],
    action: "block",
    action_effective: false,
    failure_mode: "fail_closed",
    stream_mode: "buffer",
    timeout_ms: 5000,
    config: {},
    bindings: [{ id: 1, guardrail_id: 7, scope: "site", target_id: 0, enabled: true, created_at: "" }],
    runtime: {
      invalid: false,
      last_error: "invalid regex",
      effective_stream_mode: "observe",
      downgrade_reason: "keyword 类型会改写响应，buffer 不可用",
    },
    created_at: "2026-12-14T00:00:00Z",
    updated_at: "2026-12-14T00:00:00Z",
  } as Guardrail,
  run: {
    id: 11,
    request_id: "req-1",
    api_key_id: 0,
    user_id: 0,
    group_id: 0,
    model: "gpt-4o",
    guardrail_id: 7,
    guardrail_name: "pii",
    kind: "keyword",
    stage: "pre_call",
    action: "block",
    latency_ms: 2,
    score: null,
    detail: { input_type: "request", stream: false },
    created_at: "2026-12-14T00:00:00Z",
  } as GuardrailRun,
  template: {
    id: "baseline-pii-protection",
    title: "Baseline PII protection",
    description: "Blocks common PII patterns",
    complexity: "low",
    tags: ["pii"],
    definition_count: 3,
    requires_parameters: false,
    estimated_latency_ms: 5,
    available: true,
  } as GuardrailTemplate,
  zhTemplate: {
    id: "aviation-operations-security",
    title: "航空运营安全",
    description: "防止 AI 泄露航班运营数据",
    complexity: "高",
    tags: ["航空", "安全"],
    definition_count: 5,
    requires_parameters: true,
    parameters: [
      {
        name: "brand_name",
        label: "你的航空公司/品牌名称",
        type: "string",
        required: true,
        placeholder: "例如：Acme Airlines",
      },
    ],
    estimated_latency_ms: 2000,
    available: true,
  } as GuardrailTemplate,
}));

vi.mock("@/lib/api", () => ({
  api: vi.fn((path: string, _init?: RequestInit) => {
    const url = String(path).split("?")[0];
    if (url === "/admin/guardrails") return Promise.resolve({ items: [FIXTURES.guardrail] });
    if (url === "/admin/guardrails/kinds") return Promise.resolve({ items: [] });
    if (url === "/admin/guardrails/presets") return Promise.resolve({ items: [] });
    if (url === "/admin/guardrails/templates") {
      const lang = new URLSearchParams(String(path).split("?")[1] ?? "").get("lang");
      return Promise.resolve({ items: [lang === "zh-CN" ? FIXTURES.zhTemplate : FIXTURES.template] });
    }
    if (url === "/admin/guardrails/templates/baseline-pii-protection/instantiate") {
      return Promise.resolve({
        created: ["tpl-credentials-api-keys"],
        skipped: [{ name: "tpl-financial-pii", reason: "name already exists" }],
        note: "created guardrails are disabled and unbound; review and enable them individually",
      });
    }
    if (url === "/admin/guardrails/7/test") {
      return Promise.resolve({
        action: "block",
        results: [{ guardrail_name: "pii", kind: "keyword", action: "block", reason: "命中关键词", latency_ms: 2 }],
        note: "judge/decision/http guardrails may call upstream services",
      });
    }
    if (url === "/admin/guardrail-runs") {
      return Promise.resolve({ runs: [FIXTURES.run], total: 1, page: 1, page_size: 20 });
    }
    if (url === "/admin/guardrail-runs/11") return Promise.resolve(FIXTURES.run);
    if (url === "/admin/provider-models") return Promise.resolve({ models: [] });
    if (url === "/admin/service-models") return Promise.resolve({ service_models: [] });
    if (url === "/admin/keys") return Promise.resolve({ keys: [] });
    if (url === "/admin/credentials") return Promise.resolve({ credentials: [] });
    return Promise.resolve({});
  }),
}));

function renderPage(node: ReactNode, initialEntries: string[] = ["/guardrails"]) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter
        initialEntries={initialEntries}
        future={{ v7_startTransition: true, v7_relativeSplatPath: true }}
      >
        {node}
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe("guardrail pages", () => {
  afterAll(() => {
    process.env.NODE_ENV = ORIGINAL_NODE_ENV;
  });

  beforeEach(() => {
    setLang("en");
    vi.mocked(api).mockClear();
  });

  it("highlights a runtime downgrade and shows last_error in the list", async () => {
    renderPage(<GuardrailList onCreate={() => {}} onEdit={() => {}} />);

    expect(await screen.findByText("invalid regex")).toBeTruthy();
    expect(screen.getByTestId("runtime-downgrade")).toBeTruthy();
    expect(screen.getByTestId("runtime-downgrade").textContent).toContain("observe");
    expect(screen.getAllByText("Requesters cannot disable guardrails through metadata; this switch is the only way.").length).toBeGreaterThan(0);
  });

  it("reads the runs wrapper key (not items) and sends filters", async () => {
    renderPage(<RunList />, ["/guardrails?action=block"]);

    expect(await screen.findByText("req-1")).toBeTruthy();
    expect(api).toHaveBeenCalledWith("/admin/guardrail-runs?action=block&page=1&page_size=20");
  });

  it("warns about real upstream calls and renders a block verdict", async () => {
    renderPage(<TestPanel />);

    expect(screen.getByText(/This test really calls upstream services/)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Keyword hit" }));
    // 护栏下拉由 useGuardrails 异步填充，未选中 id 时「Run test」是禁用的。
    await waitFor(() => expect((screen.getByRole("button", { name: "Run test" }) as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(screen.getByRole("button", { name: "Run test" }));

    await waitFor(() => expect(screen.getByTestId("test-action").textContent).toBe("block"));
    expect(api).toHaveBeenCalledWith(
      "/admin/guardrails/7/test",
      expect.objectContaining({ method: "POST" }),
    );
  });

  it("opens the three tabs from the page shell", async () => {
    renderPage(<GuardrailsPage />);

    expect(await screen.findByRole("heading", { name: "Guardrails" })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Run history" }));
    expect(await screen.findByText("req-1")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Test" }));
    expect(screen.getByText(/This test really calls upstream services/)).toBeTruthy();
  });

  it("opens the templates tab, instantiates and shows the pending list", async () => {
    renderPage(<GuardrailsPage />);

    fireEvent.click(screen.getByRole("button", { name: "Templates" }));
    expect(await screen.findByTestId("template-baseline-pii-protection")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Select" }));
    fireEvent.click(screen.getByRole("button", { name: "Instantiate" }));

    await waitFor(() => expect(screen.getByTestId("template-results").textContent).toContain("Created"));
    expect(api).toHaveBeenCalledWith(
      "/admin/guardrails/templates/baseline-pii-protection/instantiate",
      expect.objectContaining({ method: "POST" }),
    );
    expect(screen.getByTestId("template-results").textContent).toContain("tpl-financial-pii · name already exists");
    expect(screen.getByTestId("template-pending").textContent).toContain("Pending enable list");
    expect(screen.getByTestId("pending-tpl-credentials-api-keys")).toBeTruthy();
  });

  it("requests templates in the current language and renders localized fields after a switch", async () => {
    renderPage(<GuardrailsPage />);

    fireEvent.click(await screen.findByRole("button", { name: "Templates" }));
    expect(await screen.findByTestId("template-baseline-pii-protection")).toBeTruthy();
    expect(api).toHaveBeenCalledWith("/admin/guardrails/templates?lang=en");

    act(() => setLang("zh-CN"));

    const card = await screen.findByTestId("template-aviation-operations-security");
    expect(api).toHaveBeenCalledWith("/admin/guardrails/templates?lang=zh-CN");
    expect(card.textContent).toContain("航空运营安全");
    expect(card.textContent).toContain("高");
    expect(card.textContent).toContain("航空");

    fireEvent.click(within(card).getByRole("button", { name: "选择" }));
    expect(screen.getByLabelText("你的航空公司/品牌名称")).toBeTruthy();
    expect(screen.getByText("例如：Acme Airlines")).toBeTruthy();
  });
});
