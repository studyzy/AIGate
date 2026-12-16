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

import { ToastProvider } from "@/components/ui/Toast";
import { setLang } from "@/i18n";
import { api } from "@/lib/api";

import { CredentialsPage } from "./index";

// 只替身网络边界：页面仍走真实的 useQuery / i18n / 弹窗组件。
vi.mock("@/lib/api", () => ({
  api: vi.fn((path: string, init?: RequestInit) => {
    if (path === "/admin/credentials" && (!init || !init.method || init.method === "GET")) {
      return Promise.resolve({
        credentials: [
          {
            id: 1,
            name: "primary",
            description: "",
            secrets: [
              { key: "api_key", value: "sk-***abcd", location: "header" },
              { key: "x_extra", value: "hd-***wxyz", location: "header" },
            ],
            enabled: true,
            model_refs: 1,
            mcp_refs: 2,
            created_at: "",
            updated_at: "",
          },
          {
            id: 2,
            name: "secondary",
            description: "",
            secrets: [{ key: "api_key", value: "sk-***efgh", location: "header" }],
            enabled: false,
            model_refs: 0,
            mcp_refs: 0,
            created_at: "",
            updated_at: "",
          },
        ],
      });
    }
    if (path === "/admin/credentials" && init?.method === "POST") {
      const body = JSON.parse(String(init.body)) as { name: string };
      return Promise.resolve({
        id: 3,
        name: body.name,
        description: "",
        secrets: [{ key: "api_key", value: "sk-***new", location: "header" }],
        enabled: true,
        model_refs: 0,
        mcp_refs: 0,
        created_at: "",
        updated_at: "",
      });
    }
    if (path === "/admin/credentials/1" && init?.method === "PUT") {
      return Promise.resolve({
        id: 1,
        name: "renamed",
        description: "",
        secrets: [
          { key: "api_key", value: "sk-***abcd", location: "header" },
          { key: "x_extra", value: "hd-***wxyz", location: "header" },
        ],
        enabled: true,
        model_refs: 1,
        mcp_refs: 2,
        created_at: "",
        updated_at: "",
      });
    }
    if (path === "/admin/credentials/1" && init?.method === "DELETE") {
      return Promise.reject(new Error("credential is referenced by 1 model(s); detach them before deleting"));
    }
    return Promise.resolve({});
  }),
}));

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <ToastProvider>
        <MemoryRouter future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
          <CredentialsPage />
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

describe("CredentialsPage", () => {
  afterAll(() => {
    process.env.NODE_ENV = ORIGINAL_NODE_ENV;
  });

  beforeEach(() => {
    setLang("en");
    vi.mocked(api).mockClear();
  });

  it("renders name, masked key, references and status, and filters by search", async () => {
    renderPage();

    expect(screen.getByRole("heading", { name: "Credentials" })).toBeTruthy();
    const primary = await screen.findByTestId("credential-row-primary");
    expect(within(primary).getByText("primary")).toBeTruthy();
    expect(within(primary).getByText("sk-***abcd")).toBeTruthy();
    expect(within(primary).getByText("1 model(s) · 2 MCP server(s)")).toBeTruthy();
    expect(within(primary).getByText("Enabled")).toBeTruthy();

    const secondary = screen.getByTestId("credential-row-secondary");
    expect(within(secondary).getByText("secondary")).toBeTruthy();
    expect(within(secondary).getByText("sk-***efgh")).toBeTruthy();
    expect(within(secondary).getByText("—")).toBeTruthy();
    expect(within(secondary).getByText("Disabled")).toBeTruthy();

    fireEvent.change(screen.getByPlaceholderText("Search credentials"), { target: { value: "sec" } });
    await waitFor(() => {
      expect(screen.queryByTestId("credential-row-primary")).toBeNull();
    });
    expect(screen.getByTestId("credential-row-secondary")).toBeTruthy();
  });

  it("creates a credential from the dialog", async () => {
    renderPage();
    await screen.findByTestId("credential-row-primary");

    fireEvent.click(screen.getByRole("button", { name: "New credential" }));
    const dialog = await screen.findByRole("dialog", { name: "New credential" });
    fireEvent.change(within(dialog).getByTestId("credential-name"), { target: { value: "new-cred" } });
    fireEvent.change(within(dialog).getByTestId("credential-api-key"), { target: { value: "sk-new" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Create" }));

    await waitFor(() => {
      expect(api).toHaveBeenCalledWith("/admin/credentials", {
        method: "POST",
        body: JSON.stringify({
          name: "new-cred",
          secrets: [{ key: "api_key", value: "sk-new", location: "header" }],
          enabled: true,
        }),
      });
    });
    await waitFor(() => {
      expect(screen.queryByRole("dialog", { name: "New credential" })).toBeNull();
    });
  });

  it("renames a credential without sending secrets so existing secrets are preserved", async () => {
    renderPage();
    const row = await screen.findByTestId("credential-row-primary");

    fireEvent.click(within(row).getByRole("button", { name: "Edit" }));
    const dialog = await screen.findByRole("dialog", { name: "Edit credential" });
    const apiKeyInput = within(dialog).getByTestId("credential-api-key") as HTMLInputElement;
    expect(apiKeyInput.value).toBe("sk-***abcd");

    fireEvent.change(within(dialog).getByTestId("credential-name"), { target: { value: "renamed" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(api).toHaveBeenCalledWith("/admin/credentials/1", {
        method: "PUT",
        body: JSON.stringify({ name: "renamed" }),
      });
    });
    const putCall = vi.mocked(api).mock.calls.find(([path, init]) => path === "/admin/credentials/1" && init?.method === "PUT");
    expect(putCall).toBeTruthy();
    const sent = JSON.parse(String(putCall![1]!.body)) as Record<string, unknown>;
    expect("secrets" in sent).toBe(false);
  });

  it("replaces only the first header secret when the API key changes", async () => {
    renderPage();
    const row = await screen.findByTestId("credential-row-primary");

    fireEvent.click(within(row).getByRole("button", { name: "Edit" }));
    const dialog = await screen.findByRole("dialog", { name: "Edit credential" });
    const apiKeyInput = within(dialog).getByTestId("credential-api-key") as HTMLInputElement;
    expect(apiKeyInput.value).toBe("sk-***abcd");

    fireEvent.change(apiKeyInput, { target: { value: "sk-rotated" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));

    await waitFor(() => {
      expect(api).toHaveBeenCalledWith("/admin/credentials/1", {
        method: "PUT",
        body: JSON.stringify({
          name: "primary",
          secrets: [
            { key: "api_key", value: "sk-rotated", location: "header" },
            { key: "x_extra", value: "hd-***wxyz", location: "header" },
          ],
        }),
      });
    });
  });

  it("keeps the row and shows the error when deleting a referenced credential fails", async () => {
    renderPage();
    const row = await screen.findByTestId("credential-row-primary");

    fireEvent.click(within(row).getByRole("button", { name: "Delete" }));
    const confirm = await screen.findByRole("alertdialog", { name: 'Delete credential "primary"?' });
    fireEvent.click(within(confirm).getByRole("button", { name: "Confirm" }));

    expect(await screen.findByText("credential is referenced by 1 model(s); detach them before deleting")).toBeTruthy();
    expect(screen.getByTestId("credential-row-primary")).toBeTruthy();
  });
});
