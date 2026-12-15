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

import type { KindCapability } from "@/api/guardrails";
import { setLang } from "@/i18n";
import { api } from "@/lib/api";

import { BindingsEditor, validateBindings } from "./BindingsEditor";
import {
  buildWriteRequest,
  capabilityFor,
  defaultConfig,
  FALLBACK_KINDS,
  GuardrailForm,
  sanitizeForKind,
  topLevelActions,
  validateForm,
  type FormState,
} from "./GuardrailForm";
import { TemplateResultList } from "./GuardrailList";

// vi.hoisted 保证能力表在 vi.mock 工厂执行前已就绪，且不在工厂里引用后加载的 import。
const KINDS = vi.hoisted<KindCapability[]>(() => [
  {
    name: "keyword",
    actions: ["allow", "flag", "mask", "block"],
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
            default_action: "block",
          },
        ],
      });
    }
    if (url === "/admin/models") return Promise.resolve({ models: [] });
    if (url === "/admin/keys") return Promise.resolve({ keys: [] });
    if (url === "/admin/credentials") return Promise.resolve({ credentials: [] });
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
    expect(next.stream_mode).toBe("observe"); // keyword 不支持 buffer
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
    expect(http.config.header_secrets).toBeUndefined();

    const judge = buildWriteRequest(sanitizeForKind(baseState(), "llm_judge", FALLBACK_KINDS));
    expect(judge.failure_mode).toBeUndefined();
    expect(judge.action).toBe("block");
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
