// 本环境 NODE_ENV=production 会加载 React 生产构建，@testing-library/react 的 act 不可用。
// vi.hoisted 先于所有 import 执行，把 React 切到 development 构建；用例结束后还原。
const ORIGINAL_NODE_ENV = vi.hoisted(() => {
  const original = process.env.NODE_ENV;
  process.env.NODE_ENV = "development";
  return original;
});

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import type { ReactNode } from "react";
import { afterAll, beforeEach, describe, expect, it, vi } from "vitest";

import type { Guardrail, KindCapability } from "@/api/guardrails";
import { setLang } from "@/i18n";
import { api } from "@/lib/api";

import { BindingsEditor, validateBindings } from "./BindingsEditor";
import {
  buildWriteRequest,
  capabilityFor,
  DECISION_CHECK_ACTIONS,
  defaultConfig,
  FALLBACK_KINDS,
  GuardrailForm,
  keywordRuleActions,
  KEYWORD_RULE_ACTIONS,
  sanitizeForKind,
  topLevelActions,
  validateForm,
  type FormState,
} from "./GuardrailForm";
import { TemplateResultList } from "./GuardrailList";
import { KeywordConfig } from "./kinds/KeywordConfig";

// vi.hoisted 保证能力表在 vi.mock 工厂执行前已就绪，且不在工厂里引用后加载的 import。
const KINDS = vi.hoisted<KindCapability[]>(() => [
  {
    name: "keyword",
    actions: ["allow", "flag", "mask", "block"],
    rule_actions: ["block", "mask", "log", "tokenize"],
    supports_mask: true,
    events: ["pre_call", "post_call", "logging_only"],
    failure_modes: ["fail_closed"],
    default_failure_mode: "fail_closed",
    buffer_ok: false,
  },
  {
    name: "llm_judge",
    actions: ["allow", "flag", "block"],
    supports_mask: false,
    events: ["pre_call", "post_call", "logging_only"],
    failure_modes: [],
    default_failure_mode: "fail_open",
    buffer_ok: true,
  },
  {
    name: "decision_model",
    actions: ["allow", "flag", "block"],
    supports_mask: false,
    events: ["pre_call", "post_call", "logging_only"],
    failure_modes: ["fail_open", "fail_closed"],
    default_failure_mode: "fail_closed",
    buffer_ok: true,
  },
  {
    name: "http",
    actions: ["allow", "flag", "mask", "block"],
    supports_mask: true,
    events: ["pre_call", "post_call", "logging_only"],
    failure_modes: ["fail_open", "fail_closed"],
    default_failure_mode: "fail_closed",
    buffer_ok: false,
  },
]);

// 只替身网络边界：页面仍走真实的 useQuery / React Query / i18n。
vi.mock("@/lib/api", () => ({
  api: vi.fn((path: string) => {
    const url = String(path).split("?")[0];
    if (url === "/admin/guardrails/kinds") return Promise.resolve({ items: KINDS });
    if (url === "/admin/guardrails/presets") {
      return Promise.resolve({
        items: [
          {
            name: "us_ssn",
            category: "pii",
            description: "US social security number",
            embedded: true,
            contextual: false,
            default_action: "MASK",
          },
        ],
      });
    }
    if (url === "/admin/provider-models") return Promise.resolve({ models: [] });
    if (url === "/admin/service-models") {
      return Promise.resolve({
        service_models: [
          {
            id: 11,
            name: "guard-model",
            name_key: "guard-model",
            display_name: "Guard model",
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
          },
        ],
      });
    }
    if (url === "/admin/keys") return Promise.resolve({ keys: [] });
    if (url === "/admin/credentials") {
      return Promise.resolve({
        credentials: [
          {
            id: 3,
            name: "remote-auth",
            description: "",
            secrets: [{ key: "api_key", value: "***", location: "header" }],
            enabled: true,
            created_at: "",
            updated_at: "",
          },
        ],
      });
    }
    if (url === "/admin/guardrails") return Promise.resolve({ items: [] });
    return Promise.resolve({});
  }),
}));

function renderPage(node: ReactNode) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
        {node}
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

function baseState(): FormState {
  return {
    name: "pii",
    kind: "keyword",
    enabled: true,
    event_hooks: ["pre_call"],
    action: "block",
    failure_mode: "fail_closed",
    stream_mode: "buffer",
    timeout_ms: 5000,
    config: defaultConfig("keyword"),
    bindings: [],
  };
}

const HTTP_GUARDRAIL: Guardrail = {
  id: 7,
  name: "remote",
  kind: "http",
  enabled: true,
  event_hooks: ["pre_call"],
  action: "block",
  action_effective: false,
  failure_mode: "fail_closed",
  stream_mode: "observe",
  timeout_ms: 5000,
  // 管理面返回的 header_secrets 值是掩码后的凭据键名，不是真实键名。
  config: { url: "http://127.0.0.1:9900/guard", timeout: "5s", header_secrets: { Authorization: "****" } },
  bindings: [{ id: 1, guardrail_id: 7, scope: "site", target_id: 0, enabled: true, created_at: "" }],
  runtime: { invalid: false, effective_stream_mode: "observe" },
  created_at: "",
  updated_at: "",
};

function options(element: HTMLElement): (string | null)[] {
  return Array.from(element.querySelectorAll("option")).map((option) => option.textContent);
}

function putBody(): Record<string, unknown> {
  const call = vi
    .mocked(api)
    .mock.calls.find(([path, init]) => path === "/admin/guardrails/7" && init?.method === "PUT");
  return JSON.parse(String(call?.[1]?.body ?? "{}")) as Record<string, unknown>;
}

describe("guardrail form helpers", () => {
  afterAll(() => {
    process.env.NODE_ENV = ORIGINAL_NODE_ENV;
  });

  beforeEach(() => {
    setLang("en");
    vi.mocked(api).mockClear();
  });

  it("clears incompatible fields when the kind changes", () => {
    const next = sanitizeForKind(baseState(), "llm_judge", FALLBACK_KINDS);
    expect(next.kind).toBe("llm_judge");
    expect(next.config).toEqual(defaultConfig("llm_judge"));
    expect(next.config.words).toBeUndefined();
    // llm_judge 的 buffer_ok=true，切到它时保留 buffer；只有目标类型不支持 buffer 才归一到 observe。
    expect(next.stream_mode).toBe("buffer");
    expect(next.failure_mode).toBe("fail_open");
  });

  it("offers mask only when the capability table supports it", () => {
    expect(capabilityFor(FALLBACK_KINDS, "keyword").supports_mask).toBe(true);
    expect(capabilityFor(FALLBACK_KINDS, "keyword").actions).toContain("mask");
    expect(capabilityFor(FALLBACK_KINDS, "llm_judge").actions).not.toContain("mask");
    // 顶层 action 不接受 mask（规则级动作才有），http 完全没有顶层 action。
    expect(topLevelActions("keyword", capabilityFor(FALLBACK_KINDS, "keyword"))).not.toContain("mask");
    expect(topLevelActions("http", capabilityFor(FALLBACK_KINDS, "http"))).toEqual([]);
  });

  it("varies failure_mode choices by kind (keyword only fail_closed)", () => {
    expect(capabilityFor(FALLBACK_KINDS, "keyword").failure_modes).toEqual(["fail_closed"]);
    expect(capabilityFor(FALLBACK_KINDS, "decision_model").failure_modes).toEqual(["fail_open", "fail_closed"]);
    expect(capabilityFor(FALLBACK_KINDS, "llm_judge").failure_modes).toEqual([]);
  });

  it("omits fields the admin API rejects on write", () => {
    const http = buildWriteRequest(sanitizeForKind(baseState(), "http", FALLBACK_KINDS));
    expect(http.action).toBeUndefined();
    expect(http.failure_mode).toBe("fail_closed");
    expect(http.config).not.toHaveProperty("header_secrets");

    const judge = buildWriteRequest(sanitizeForKind(baseState(), "llm_judge", FALLBACK_KINDS));
    expect(judge.failure_mode).toBeUndefined();
    expect(judge.action).toBe("block");
  });

  it("editing http without touching config keeps header_secrets (omits config on PUT)", async () => {
    renderPage(<GuardrailForm guardrail={HTTP_GUARDRAIL} onClose={() => {}} />);
    await waitFor(() => expect(api).toHaveBeenCalledWith("/admin/guardrails/kinds"));

    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "renamed" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() =>
      expect(api).toHaveBeenCalledWith("/admin/guardrails/7", expect.objectContaining({ method: "PUT" })),
    );
    // PUT 的 config 是指针：省略即沿用 DB 原串，掩码值不会被写回、鉴权头也不会丢。
    const body = putBody();
    expect(body.name).toBe("renamed");
    expect(body.config).toBeUndefined();
  });

  it("editing http config requires re-selecting masked header_secrets", async () => {
    renderPage(<GuardrailForm guardrail={HTTP_GUARDRAIL} onClose={() => {}} />);
    await waitFor(() => expect(api).toHaveBeenCalledWith("/admin/guardrails/kinds"));

    fireEvent.change(screen.getByLabelText("Remote endpoint URL"), {
      target: { value: "http://127.0.0.1:9901/guard" },
    });
    expect(screen.getByText(/Re-select the credential keys/)).toBeTruthy();
    expect((screen.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);

    const secretSelect = await screen.findByTestId("http-secret-key-0");
    await waitFor(() => expect(secretSelect.querySelector('option[value="api_key"]')).not.toBeNull());
    fireEvent.change(secretSelect, { target: { value: "api_key" } });
    expect(screen.queryByText(/Re-select the credential keys/)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() =>
      expect(api).toHaveBeenCalledWith("/admin/guardrails/7", expect.objectContaining({ method: "PUT" })),
    );
    const body = putBody();
    const config = body.config as Record<string, unknown>;
    expect(config.url).toBe("http://127.0.0.1:9901/guard");
    expect(config.header_secrets).toEqual({ Authorization: "api_key" }); // 真实凭据键名，非掩码
  });

  it("uses each Kind's Validate action set for rules, not capability.actions", async () => {
    expect(KEYWORD_RULE_ACTIONS).toEqual(["block", "mask", "log", "tokenize"]);
    expect(DECISION_CHECK_ACTIONS).toEqual(["block", "log"]);
    expect(
      keywordRuleActions({ ...capabilityFor(KINDS, "keyword"), supports_mask: false, rule_actions: undefined }),
    ).toEqual(["block", "log"]);

    renderPage(<GuardrailForm guardrail={null} onClose={() => {}} />);
    expect(options(await screen.findByTestId("keyword-word-action-0"))).toEqual(["block", "mask", "log", "tokenize"]);
    fireEvent.change(screen.getByLabelText("Kind"), { target: { value: "decision_model" } });
    fireEvent.click(screen.getByRole("button", { name: "Add check" }));
    expect(options(await screen.findByTestId("decision-check-action-0"))).toEqual(["block", "log"]);
  });

  it("applies a preset's default_action to the rule and clears the pattern name", () => {
    const onChange = vi.fn();
    const presets = [
      { name: "secret", category: "pii", description: "", embedded: true, contextual: false, default_action: "MASK" },
    ];
    renderPage(
      <KeywordConfig
        config={{ patterns: [{ name: "custom", regex: "x", preset: "", action: "block" }] }}
        onChange={onChange}
        actions={KEYWORD_RULE_ACTIONS}
        presets={presets}
      />,
    );

    fireEvent.change(screen.getByLabelText("Preset"), { target: { value: "secret" } });
    const next = onChange.mock.calls.at(-1)?.[0] as { patterns: Record<string, string>[] };
    expect(next.patterns[0]).toMatchObject({ name: "", regex: "", preset: "secret", action: "mask" });
  });

  it("requires target_id 0 for site bindings", () => {
    expect(validateBindings([{ scope: "site", target_id: 3, enabled: true }])).toBe(
      "guardrail.binding.siteTargetZero",
    );
    expect(validateBindings([{ scope: "site", target_id: 0, enabled: true }])).toBeNull();
    expect(validateBindings([{ scope: "model", target_id: 0, enabled: true }])).toBe(
      "guardrail.binding.targetRequired",
    );
    const invalid = validateForm({ ...baseState(), bindings: [{ scope: "site", target_id: 3, enabled: true }] });
    expect(invalid).toBe("guardrail.binding.siteTargetZero");
  });

  it("renders each kind's config form after switching the kind", async () => {
    renderPage(<GuardrailForm guardrail={null} onClose={() => {}} />);
    expect(screen.getByText("Words")).toBeTruthy();

    const kind = screen.getByLabelText("Kind");
    const expectations: [string, string][] = [
      ["llm_judge", "Criteria"],
      ["decision_model", "Checks"],
      ["http", "Remote endpoint URL"],
      ["keyword", "Words"],
    ];
    for (const [nextKind, label] of expectations) {
      fireEvent.change(kind, { target: { value: nextKind } });
      expect(await screen.findByText(label)).toBeTruthy();
    }
  });

  it("drops mask and the failure policy switch when switching to llm_judge", async () => {
    renderPage(<GuardrailForm guardrail={null} onClose={() => {}} />);
    await waitFor(() => expect(api).toHaveBeenCalledWith("/admin/guardrails/kinds"));

    // keyword 的规则级动作里有 mask；顶层动作里没有。
    const ruleAction = await screen.findByTestId("keyword-word-action-0");
    expect(Array.from(ruleAction.querySelectorAll("option")).map((o) => o.textContent)).toContain("mask");
    const topLevel = screen.getByLabelText("Default action");
    expect(Array.from(topLevel.querySelectorAll("option")).map((o) => o.textContent)).not.toContain("mask");
    expect(screen.getByLabelText("Failure policy")).toBeTruthy();

    fireEvent.change(screen.getByLabelText("Kind"), { target: { value: "llm_judge" } });

    await waitFor(() => expect(screen.queryByTestId("keyword-word-action-0")).toBeNull());
    expect(screen.queryByLabelText("Failure policy")).toBeNull();
    expect(screen.getAllByText("The judge is always fail-open and has no switch.").length).toBeGreaterThan(0);
  });

  it("shows a binding validation error next to the editor", () => {
    renderPage(
      <BindingsEditor value={[{ scope: "site", target_id: 7, enabled: true }]} onChange={() => {}} />,
    );
    expect(screen.getByText("A site binding must have target_id 0.")).toBeTruthy();
  });

  it("offers downstream service models for model-scope bindings", async () => {
    // 裁决 37：scope=model 的 target_id 指下游 service_models.id，不是上游 provider model。
    // 选错维度会被后端以 400「service model N not found」拒绝，所以下拉必须来自 /admin/service-models。
    renderPage(<BindingsEditor value={[{ scope: "model", target_id: 0, enabled: true }]} onChange={() => {}} />);

    const select = (await screen.findByTestId("binding-target-0")) as HTMLSelectElement;
    await waitFor(() => expect(select.querySelector('option[value="11"]')).not.toBeNull());
    expect(options(select)).toContain("guard-model (#11)");
    expect(vi.mocked(api).mock.calls.some(([path]) => path === "/admin/service-models")).toBe(true);
  });

  it("renders template instantiation results as created and skipped groups", () => {
    renderPage(
      <TemplateResultList
        results={[
          { name: "pii-filter", status: "created" },
          { name: "pii-filter", status: "skipped", reason: "name conflict" },
        ]}
      />,
    );
    expect(screen.getByText("Created")).toBeTruthy();
    expect(screen.getByText("Skipped")).toBeTruthy();
    expect(screen.getByText("pii-filter · name conflict")).toBeTruthy();
  });
});
