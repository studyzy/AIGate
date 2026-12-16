import { useQuery } from "@tanstack/react-query";
import { useState } from "react";

import type { Credential, MCPConnectionTest, MCPServer, MCPServerInput, MCPTool } from "@/api/types";
import { Drawer } from "@/components/ui/Overlay";
import { Badge, Button, ErrorText, Field, Input, Select } from "@/components/ui/primitives";
import { useApiMutation } from "@/hooks/useApiMutation";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";

interface HeaderRow {
  key: string;
  value: string;
}

interface Form {
  name: string;
  alias: string;
  description: string;
  transport: string;
  url: string;
  auth_mode: string;
  credential_id: number;
  headers: HeaderRow[];
  timeout_seconds: number;
}

/** 两个工具名单的原始文本草稿；逐字键入时不做归一化，避免吃掉逗号与尾随空格。 */
interface ToolDrafts {
  tool_allowlist: string;
  tool_denylist: string;
}

function initialForm(server: MCPServer | null): Form {
  return {
    name: server?.name ?? "",
    alias: server?.alias ?? "",
    description: server?.description ?? "",
    transport: server?.transport ?? "http",
    url: server?.url ?? "",
    auth_mode: server?.auth_mode ?? "none",
    credential_id: server?.credential_id ?? 0,
    headers: Object.entries(server?.custom_headers ?? {}).map(([key, value]) => ({ key, value })),
    timeout_seconds: server?.timeout_seconds ?? 60,
  };
}

function initialDrafts(server: MCPServer | null): ToolDrafts {
  return {
    tool_allowlist: (server?.tool_allowlist ?? []).join(", "),
    tool_denylist: (server?.tool_denylist ?? []).join(", "),
  };
}

/** 逗号分隔的工具名文本转数组；空串 = 不启用该名单。 */
function parseToolList(raw: string): string[] {
  return raw.split(/[,\n]/).map((v) => v.trim()).filter(Boolean);
}

/** 表单转管理面入参：凭据只在 credential 模式下提交，避免服务端拒绝残留的 credential_id。 */
function toInput(form: Form, drafts: ToolDrafts): MCPServerInput {
  const custom_headers: Record<string, string> = {};
  form.headers.forEach((row) => {
    const key = row.key.trim();
    if (key) custom_headers[key] = row.value;
  });
  return {
    name: form.name.trim(),
    alias: form.alias.trim(),
    description: form.description,
    transport: form.transport,
    url: form.url.trim(),
    auth_mode: form.auth_mode,
    credential_id: form.auth_mode === "credential" ? form.credential_id : 0,
    custom_headers,
    tool_allowlist: parseToolList(drafts.tool_allowlist),
    tool_denylist: parseToolList(drafts.tool_denylist),
    timeout_seconds: form.timeout_seconds,
  };
}

export function MCPServerDrawer({ server, onClose }: { server: MCPServer | null; onClose: () => void }) {
  const { t } = useI18n();
  const [form, setForm] = useState<Form>(() => initialForm(server));
  const [drafts, setDrafts] = useState<ToolDrafts>(() => initialDrafts(server));
  const [error, setError] = useState("");
  const [catalog, setCatalog] = useState<MCPTool[] | null>(null);
  const [loadingCatalog, setLoadingCatalog] = useState(false);
  const [testResult, setTestResult] = useState<MCPConnectionTest | null>(null);
  const [testing, setTesting] = useState(false);

  // 复用现有凭据下拉；响应里只有凭据名与 id，没有明文 token。
  const credentials = useQuery({
    queryKey: ["credentials"],
    queryFn: () => api<{ credentials: Credential[] }>("/admin/credentials"),
  });

  const save = useApiMutation([["mcp-servers"], ["mcp-tools"]], () =>
    api<MCPServer>(server ? "/admin/mcp/servers/" + server.id : "/admin/mcp/servers", {
      method: server ? "PUT" : "POST",
      body: JSON.stringify(toInput(form, drafts)),
    }), { onSuccess: onClose });

  const set = <K extends keyof Form>(key: K, value: Form[K]) => setForm((f) => ({ ...f, [key]: value }));
  const setDraft = (key: keyof ToolDrafts, value: string) => setDrafts((d) => ({ ...d, [key]: value }));
  // 只在离开输入框时把草稿归一化成规范文本；提交点 toInput 会再解析一次。
  const commitDraft = (key: keyof ToolDrafts) =>
    setDrafts((d) => ({ ...d, [key]: parseToolList(d[key]).join(", ") }));
  // 目录勾选同步草稿：以解析后的名单为基准增删，再写回可编辑文本。
  const toggleTool = (list: keyof ToolDrafts, name: string) =>
    setDrafts((d) => {
      const current = parseToolList(d[list]);
      const next = current.includes(name) ? current.filter((v) => v !== name) : [...current, name];
      return { ...d, [list]: next.join(", ") };
    });

  // 只有已保存的服务器能拉目录；未保存表单的目录要靠「测试连接」的预览。
  async function loadCatalog() {
    if (!server) return;
    setLoadingCatalog(true);
    setError("");
    try {
      const res = await api<{ tools: MCPTool[] }>("/admin/mcp/servers/" + server.id + "/tools");
      setCatalog(res.tools.filter((tool) => tool.allowed));
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoadingCatalog(false);
    }
  }

  // 新建走未保存表单探测，编辑走已保存配置的探测端点。
  async function runTest() {
    setTesting(true);
    setError("");
    setTestResult(null);
    try {
      const path = server ? "/admin/mcp/servers/" + server.id + "/test" : "/admin/mcp/servers/test";
      const init: RequestInit = server
        ? { method: "POST" }
        : { method: "POST", body: JSON.stringify(toInput(form, drafts)) };
      setTestResult(await api<MCPConnectionTest>(path, init));
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setTesting(false);
    }
  }

  const allowedTools = catalog ?? [];

  return (
    <Drawer
      open
      title={server ? t("mcp.edit") : t("mcp.new")}
      onClose={onClose}
      footer={
        <>
          <Button variant="secondary" onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button
            disabled={save.isPending}
            onClick={() => {
              if (form.name.trim() === "") {
                setError(t("mcp.nameRequired"));
                return;
              }
              save.mutate();
            }}
          >
            {t("common.save")}
          </Button>
        </>
      }
    >
      <div className="space-y-3">
        <Field label={t("mcp.name")}>
          <Input value={form.name} onChange={(e) => set("name", e.target.value)} />
        </Field>
        <Field label={t("mcp.alias")} hint={server ? t("mcp.prefix") + ": " + server.prefix : undefined}>
          <Input value={form.alias} onChange={(e) => set("alias", e.target.value)} />
        </Field>
        <Field label={t("mcp.description")}>
          <Input value={form.description} onChange={(e) => set("description", e.target.value)} />
        </Field>
        <Field label={t("mcp.transport")}>
          <Select value={form.transport} onChange={(e) => set("transport", e.target.value)}>
            <option value="http">Streamable HTTP</option>
            <option value="sse">SSE</option>
          </Select>
        </Field>
        <Field label={t("mcp.url")}>
          <Input value={form.url} onChange={(e) => set("url", e.target.value)} />
        </Field>
        <Field label={t("mcp.authMode")}>
          <Select
            value={form.auth_mode}
            onChange={(e) => set("auth_mode", e.target.value)}
          >
            <option value="none">{t("mcp.authNone")}</option>
            <option value="credential">{t("mcp.credential")}</option>
          </Select>
        </Field>
        {form.auth_mode === "credential" ? (
          <Field label={t("mcp.credential")}>
            <Select value={form.credential_id} onChange={(e) => set("credential_id", Number(e.target.value))}>
              <option value={0}>{t("mcp.selectCredential")}</option>
              {(credentials.data?.credentials ?? []).map((c) => (
                <option key={c.id} value={c.id}>
                  {c.name}
                </option>
              ))}
            </Select>
          </Field>
        ) : null}
        <div className="space-y-2">
          <div className="text-sm font-medium text-slate-700">{t("mcp.customHeaders")}</div>
          {form.headers.map((row, index) => (
            <div key={index} className="grid grid-cols-[1fr_1fr_auto] gap-2">
              <Input
                aria-label={t("mcp.headerKey")}
                value={row.key}
                onChange={(e) =>
                  setForm((f) => ({ ...f, headers: f.headers.map((h, i) => (i === index ? { ...h, key: e.target.value } : h)) }))
                }
              />
              <Input
                aria-label={t("mcp.headerValue")}
                value={row.value}
                onChange={(e) =>
                  setForm((f) => ({ ...f, headers: f.headers.map((h, i) => (i === index ? { ...h, value: e.target.value } : h)) }))
                }
              />
              <Button
                variant="ghost"
                className="text-red-600"
                onClick={() => setForm((f) => ({ ...f, headers: f.headers.filter((_, i) => i !== index) }))}
              >
                ×
              </Button>
            </div>
          ))}
          <Button variant="secondary" onClick={() => set("headers", [...form.headers, { key: "", value: "" }])}>
            {t("mcp.addHeader")}
          </Button>
        </div>
        <Field label={t("mcp.toolAllowlist")} hint={t("mcp.toolListHint")}>
          <Input
            value={drafts.tool_allowlist}
            onChange={(e) => setDraft("tool_allowlist", e.target.value)}
            onBlur={() => commitDraft("tool_allowlist")}
          />
        </Field>
        <Field label={t("mcp.toolDenylist")} hint={t("mcp.toolListHint")}>
          <Input
            value={drafts.tool_denylist}
            onChange={(e) => setDraft("tool_denylist", e.target.value)}
            onBlur={() => commitDraft("tool_denylist")}
          />
        </Field>
        <div className="space-y-2">
          <Button variant="secondary" onClick={() => void loadCatalog()} disabled={!server || loadingCatalog}>
            {t("mcp.fetchTools")}
          </Button>
          {!server ? <p className="text-xs text-slate-500">{t("mcp.savedOnlyToolsHint")}</p> : null}
          {catalog && allowedTools.length === 0 ? <p className="text-xs text-slate-500">{t("mcp.noTools")}</p> : null}
          {catalog && allowedTools.length > 0 ? (
            <div className="rounded-md border border-line p-2">
              <div className="mb-1 text-xs text-slate-500">{t("mcp.toolCatalogHint")}</div>
              {allowedTools.map((tool) => (
                <div key={tool.name} className="flex items-center justify-between gap-2 py-0.5 text-sm">
                  <span title={tool.description}>{tool.name}</span>
                  <div className="flex gap-3">
                    <label className="flex items-center gap-1 text-xs">
                      <input
                        type="checkbox"
                        aria-label={tool.name + " allowlist"}
                        checked={parseToolList(drafts.tool_allowlist).includes(tool.name)}
                        onChange={() => toggleTool("tool_allowlist", tool.name)}
                      />
                      {t("mcp.toolAllowlist")}
                    </label>
                    <label className="flex items-center gap-1 text-xs">
                      <input
                        type="checkbox"
                        aria-label={tool.name + " denylist"}
                        checked={parseToolList(drafts.tool_denylist).includes(tool.name)}
                        onChange={() => toggleTool("tool_denylist", tool.name)}
                      />
                      {t("mcp.toolDenylist")}
                    </label>
                  </div>
                </div>
              ))}
            </div>
          ) : null}
        </div>
        <Field label={t("mcp.timeout")}>
          <Input
            type="number"
            min={1}
            value={form.timeout_seconds}
            onChange={(e) => set("timeout_seconds", Number(e.target.value))}
          />
        </Field>
        <div className="flex items-center gap-2">
          <Button variant="secondary" onClick={() => void runTest()} disabled={testing}>
            {t("mcp.test")}
          </Button>
          {testResult ? (
            <Badge tone={testResult.ok ? "green" : "red"}>
              {testResult.ok
                ? t("mcp.testOk", { ms: testResult.latency_ms, count: testResult.tool_count })
                : [t("mcp.testFailed"), testResult.message || testResult.error_kind].filter(Boolean).join(": ")}
            </Badge>
          ) : null}
        </div>
        {testResult?.ok ? (
          <div className="rounded-md border border-line p-2 text-xs text-slate-600">
            <div>{t("mcp.testInfo", { name: testResult.server_name, version: testResult.server_version })}</div>
            <div className="mt-1">{t("mcp.toolsPreview")}: {testResult.tools_preview.map((tool) => tool.name).join(", ") || "—"}</div>
          </div>
        ) : null}
        {error ? <ErrorText>{error}</ErrorText> : null}
      </div>
    </Drawer>
  );
}
