import { useQueries, useQuery } from "@tanstack/react-query";
import { useState } from "react";

import type {
  ApiKey,
  KeyInput,
  KeyMCPServerGrant,
  KeyServiceModelBinding,
  MCPServer,
  MCPTool,
  ServiceModel,
  User,
  UserGroup,
} from "@/api/types";
import { QuotaRuleEditor } from "@/components/QuotaRuleEditor";
import { TokenDialog } from "@/components/TokenDialog";
import { ConfirmDialog, Drawer } from "@/components/ui/Overlay";
import { Table, type Column } from "@/components/ui/Table";
import { QueryError } from "@/components/ui/QueryError";
import { Badge, Button, EmptyState, Field, Input, PageHeader, Select, Spinner } from "@/components/ui/primitives";
import { useApiMutation } from "@/hooks/useApiMutation";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";
import { formatDateTime } from "@/lib/format";

export function KeysPage() {
  const { t } = useI18n();
  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<ApiKey | null>(null);
  const [deleting, setDeleting] = useState<ApiKey | null>(null);
  const [rotating, setRotating] = useState<ApiKey | null>(null);
  const [plainToken, setPlainToken] = useState("");

  const list = useQuery({ queryKey: ["keys"], queryFn: () => api<{ keys: ApiKey[] }>("/admin/keys") });
  const users = useQuery({ queryKey: ["users"], queryFn: () => api<{ users: User[] }>("/admin/users") });
  const groups = useQuery({ queryKey: ["groups"], queryFn: () => api<{ user_groups: UserGroup[] }>("/admin/user-groups") });

  const remove = useApiMutation([["keys"]], (id: number) => api("/admin/keys/" + id, { method: "DELETE" }), {
    onSuccess: () => setDeleting(null),
  });
  const rotate = useApiMutation([["keys"]], (id: number) =>
    api<ApiKey>("/admin/keys/" + id + "/rotate", { method: "POST" }), {
    onSuccess: (data) => {
      setRotating(null);
      if (data.token) setPlainToken(data.token);
    },
  });

  const userName = new Map<number, string>();
  (users.data?.users ?? []).forEach((u) => userName.set(u.id, u.username));
  const groupName = new Map<number, string>();
  (groups.data?.user_groups ?? []).forEach((g) => groupName.set(g.id, g.name));

  const columns: Column<ApiKey>[] = [
    { key: "name", header: t("key.name"), render: (k) => <span className="font-medium">{k.name}</span> },
    { key: "prefix", header: t("key.prefix"), render: (k) => <span className="font-mono text-xs">{k.proxy_token_prefix}…</span> },
    { key: "user", header: t("key.user"), render: (k) => userName.get(k.user_id) ?? "#" + k.user_id },
    { key: "group", header: t("key.group"), render: (k) => groupName.get(k.group_id) ?? "—" },
    {
      key: "models",
      header: t("key.bindings"),
      render: (k) => k.bindings.map((b) => (b.service_model_id === 0 ? t("key.allModels") : b.name)).join(", ") || "—",
    },
    {
      key: "status",
      header: t("common.enabled"),
      render: (k) => (k.enabled ? <Badge tone="green">{t("common.enabled")}</Badge> : <Badge>{t("common.disabled")}</Badge>),
    },
    { key: "expires", header: t("key.expiresAt"), render: (k) => (k.expires_at ? formatDateTime(k.expires_at) : t("common.never")) },
    {
      key: "actions",
      header: t("common.actions"),
      render: (k) => (
        <div className="flex gap-1">
          <Button variant="ghost" onClick={() => setEditing(k)}>
            {t("common.edit")}
          </Button>
          <Button variant="ghost" onClick={() => setRotating(k)}>
            {t("key.rotate")}
          </Button>
          <Button variant="ghost" className="text-red-600" onClick={() => setDeleting(k)}>
            {t("common.delete")}
          </Button>
        </div>
      ),
    },
  ];

  return (
    <section>
      <PageHeader title={t("key.title")} actions={<Button onClick={() => setCreating(true)}>{t("key.new")}</Button>} />
      {list.isError ? (
        <QueryError error={list.error} onRetry={() => void list.refetch()} />
      ) : list.isLoading ? (
        <Spinner label={t("common.loading")} />
      ) : (
        <Table
          columns={columns}
          rows={list.data?.keys ?? []}
          rowKey={(k) => k.id}
          empty={
            <EmptyState
              title={t("key.emptyTitle")}
              description={t("key.emptyHint")}
              action={<Button onClick={() => setCreating(true)}>{t("key.new")}</Button>}
            />
          }
        />
      )}

      {creating || editing ? (
        <KeyDrawer
          apiKey={editing}
          users={users.data?.users ?? []}
          groups={groups.data?.user_groups ?? []}
          onClose={() => {
            setCreating(false);
            setEditing(null);
          }}
          onCreated={setPlainToken}
        />
      ) : null}

      {plainToken ? <TokenDialog token={plainToken} onClose={() => setPlainToken("")} /> : null}

      <ConfirmDialog
        open={deleting !== null}
        title={t("common.deleteConfirm")}
        description={deleting?.name}
        danger
        busy={remove.isPending}
        onCancel={() => setDeleting(null)}
        onConfirm={() => deleting && remove.mutate(deleting.id)}
      />
      <ConfirmDialog
        open={rotating !== null}
        title={t("key.rotateConfirm")}
        description={rotating?.name}
        confirmLabel={t("key.rotate")}
        busy={rotate.isPending}
        onCancel={() => setRotating(null)}
        onConfirm={() => rotating && rotate.mutate(rotating.id)}
      />
    </section>
  );
}

// 按模型限流的编辑行：name 是下游模型名，两个上限用数字承接，保存时合并成完整 map。
type ModelLimitRow = { name: string; rpm: number; tpm: number };

/** rowsFromLimits 把回显的两张 map 合成行：任一指标非零的模型都要出现，避免编辑时丢配置。 */
function rowsFromLimits(rpm: Record<string, number>, tpm: Record<string, number>): ModelLimitRow[] {
  return [...new Set([...Object.keys(rpm), ...Object.keys(tpm)])].map((name) => ({
    name,
    rpm: rpm[name] ?? 0,
    tpm: tpm[name] ?? 0,
  }));
}

/** toLimit 把输入收敛成非负整数：服务端拒绝负值与小数。 */
function toLimit(value: number): number {
  return Number.isFinite(value) ? Math.max(0, Math.trunc(value)) : 0;
}

/** limitsFromRows 把行还原成两张完整 map：空模型名与两值皆 0 的行不提交。 */
function limitsFromRows(rows: ModelLimitRow[]) {
  const model_rpm_limit: Record<string, number> = {};
  const model_tpm_limit: Record<string, number> = {};
  for (const row of rows) {
    if (!row.name) continue;
    const rpm = toLimit(row.rpm);
    const tpm = toLimit(row.tpm);
    if (rpm > 0) model_rpm_limit[row.name] = rpm;
    if (tpm > 0) model_tpm_limit[row.name] = tpm;
  }
  return { model_rpm_limit, model_tpm_limit };
}

function KeyDrawer({
  apiKey,
  users,
  groups,
  onClose,
  onCreated,
}: {
  apiKey: ApiKey | null;
  users: User[];
  groups: UserGroup[];
  onClose: () => void;
  onCreated: (token: string) => void;
}) {
  const { t } = useI18n();
  // 密钥只绑定下游模型（可见性），与上游无关。
  const serviceModels = useQuery({
    queryKey: ["service-models"],
    queryFn: () => api<{ service_models: ServiceModel[] }>("/admin/service-models"),
  });
  const [form, setForm] = useState<KeyInput>({
    name: apiKey?.name ?? "",
    user_id: apiKey?.user_id ?? 0,
    group_id: apiKey?.group_id ?? 0,
    max_tokens: apiKey?.max_tokens ?? 0,
    token_quota_rules: apiKey?.token_quota_rules ?? "",
    rpm_limit: apiKey?.rpm_limit ?? 0,
    tpm_limit: apiKey?.tpm_limit ?? 0,
    model_rpm_limit: { ...(apiKey?.model_rpm_limit ?? {}) },
    model_tpm_limit: { ...(apiKey?.model_tpm_limit ?? {}) },
    expires_at: apiKey?.expires_at ?? null,
    bindings: (apiKey?.bindings ?? []).map((b: KeyServiceModelBinding) => ({ service_model_id: b.service_model_id })),
    mcp_servers: (apiKey?.mcp_servers ?? []).map((g) => ({ server_id: g.server_id, allowed_tools: [...g.allowed_tools] })),
  });
  // 编辑行从回显值初始化；保存时按行重建完整 map（PUT 语义为按指标整体替换）。
  const [modelRows, setModelRows] = useState<ModelLimitRow[]>(() =>
    rowsFromLimits(form.model_rpm_limit ?? {}, form.model_tpm_limit ?? {}));

  const save = useApiMutation([["keys"], ["usage-summary"]], () => {
    const payload = {
      ...form,
      expires_at: form.expires_at ? new Date(form.expires_at).toISOString() : null,
      bindings: form.bindings,
      rpm_limit: toLimit(form.rpm_limit),
      tpm_limit: toLimit(form.tpm_limit),
      ...limitsFromRows(modelRows),
    };
    // mcp_servers 是全量替换且只在编辑态接受：只提交 server_id 与 allowed_tools。
    if (apiKey) {
      payload.mcp_servers = (form.mcp_servers ?? []).map((g) => ({
        server_id: g.server_id,
        allowed_tools: g.allowed_tools,
      }));
    } else {
      delete payload.mcp_servers;
    }
    return api<ApiKey>(apiKey ? "/admin/keys/" + apiKey.id : "/admin/keys", {
      method: apiKey ? "PUT" : "POST",
      body: JSON.stringify(payload),
    });
  }, {
    onSuccess: (data: ApiKey) => {
      onClose();
      if (!apiKey && data.token) onCreated(data.token);
    },
  });

  const set = <K extends keyof KeyInput>(key: K, value: KeyInput[K]) => setForm((f) => ({ ...f, [key]: value }));
  // service_model_id=0 是通配项，与正 ID 互斥：勾选它清空其余，勾选其余时移除它。
  const toggleBinding = (id: number) =>
    setForm((f) => {
      if (id === 0) {
        const all = f.bindings.some((b) => b.service_model_id === 0);
        return { ...f, bindings: all ? [] : [{ service_model_id: 0 }] };
      }
      const bindings = f.bindings.filter((b) => b.service_model_id > 0);
      return {
        ...f,
        bindings: bindings.some((b) => b.service_model_id === id)
          ? bindings.filter((b) => b.service_model_id !== id)
          : [...bindings, { service_model_id: id }],
      };
    });
  const setModelRow = (index: number, patch: Partial<ModelLimitRow>) =>
    setModelRows((rows) => rows.map((row, i) => (i === index ? { ...row, ...patch } : row)));
  const allModels = form.bindings.some((b) => b.service_model_id === 0);

  return (
    <Drawer
      open
      title={apiKey ? t("key.edit") : t("key.new")}
      onClose={onClose}
      footer={
        <>
          <Button variant="secondary" onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button onClick={() => save.mutate()} disabled={save.isPending || form.name.trim() === ""}>
            {t("common.save")}
          </Button>
        </>
      }
    >
      <div className="space-y-3">
        <Field label={t("key.name")}>
          <Input value={form.name} onChange={(e) => set("name", e.target.value)} />
        </Field>
        <Field label={t("key.user")}>
          <Select value={form.user_id} onChange={(e) => set("user_id", Number(e.target.value))}>
            <option value={0}>{t("common.select")}</option>
            {users.map((u) => (
              <option key={u.id} value={u.id}>
                {u.username}
              </option>
            ))}
          </Select>
        </Field>
        <Field label={t("key.group")}>
          <Select value={form.group_id} onChange={(e) => set("group_id", Number(e.target.value))}>
            <option value={0}>{t("common.select")}</option>
            {groups.map((g) => (
              <option key={g.id} value={g.id}>
                {g.name}
              </option>
            ))}
          </Select>
        </Field>
        <Field label={t("key.maxTokens")}>
          <Input type="number" min={0} value={form.max_tokens} onChange={(e) => set("max_tokens", Number(e.target.value))} />
        </Field>
        <div className="flex items-end gap-3">
          <div className="flex-1">
            <Field label={t("key.rpm")} hint={t("model.rpmHint")}>
              <Input
                type="number"
                min={0}
                value={form.rpm_limit}
                onChange={(e) => set("rpm_limit", Number(e.target.value))}
              />
            </Field>
          </div>
          <div className="flex-1">
            <Field label={t("key.tpm")}>
              <Input
                type="number"
                min={0}
                value={form.tpm_limit}
                onChange={(e) => set("tpm_limit", Number(e.target.value))}
              />
            </Field>
          </div>
        </div>
        <Field label={t("key.expiresAt")} hint={t("common.never")}>
          <Input
            type="date"
            value={form.expires_at ? form.expires_at.slice(0, 10) : ""}
            onChange={(e) => set("expires_at", e.target.value ? e.target.value + "T00:00:00Z" : null)}
          />
        </Field>
        <div>
          <div className="mb-1 text-sm font-medium text-slate-700">{t("key.quota")}</div>
          <QuotaRuleEditor value={form.token_quota_rules ?? ""} onChange={(next) => set("token_quota_rules", next)} />
        </div>
        <div className="space-y-2">
          <div className="text-sm font-medium text-slate-700">{t("key.bindings")}</div>
          <label className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              aria-label={t("key.allModels")}
              data-testid="binding-all-models"
              checked={allModels}
              onChange={() => toggleBinding(0)}
            />
            <span>{t("key.allModels")}</span>
            <span className="text-xs text-slate-500">{t("key.allModelsHint")}</span>
          </label>
          <div className="space-y-1">
            {(serviceModels.data?.service_models ?? []).map((m) => (
              <label key={m.id} className="flex items-center gap-2 text-sm">
                <input
                  type="checkbox"
                  aria-label={m.name}
                  data-testid={"binding-model-" + m.id}
                  checked={form.bindings.some((b) => b.service_model_id === m.id)}
                  disabled={allModels}
                  onChange={() => toggleBinding(m.id)}
                />
                <span>{m.name}</span>
                {m.enabled === false ? <span className="text-xs text-slate-500">{t("common.disabled")}</span> : null}
              </label>
            ))}
          </div>
        </div>
        <div className="space-y-2">
          <div className="text-sm font-medium text-slate-700">{t("key.modelRateLimits")}</div>
          {modelRows.map((row, index) => (
            <div key={index} className="grid grid-cols-[1.6fr_1fr_1fr_auto] gap-2">
              <Select
                value={row.name}
                data-testid={"model-limit-name-" + index}
                onChange={(e) => setModelRow(index, { name: e.target.value })}
              >
                <option value="">{t("key.selectModel")}</option>
                {(serviceModels.data?.service_models ?? []).map((m) => (
                  <option key={m.id} value={m.name}>
                    {m.name}
                  </option>
                ))}
              </Select>
              <Input
                type="number"
                min={0}
                value={row.rpm}
                placeholder={t("key.rpm")}
                data-testid={"model-limit-rpm-" + index}
                onChange={(e) => setModelRow(index, { rpm: Number(e.target.value) })}
              />
              <Input
                type="number"
                min={0}
                value={row.tpm}
                placeholder={t("key.tpm")}
                data-testid={"model-limit-tpm-" + index}
                onChange={(e) => setModelRow(index, { tpm: Number(e.target.value) })}
              />
              <Button
                variant="ghost"
                className="text-red-600"
                onClick={() => setModelRows((rows) => rows.filter((_, i) => i !== index))}
              >
                ×
              </Button>
            </div>
          ))}
          <Button
            variant="secondary"
            onClick={() => setModelRows((rows) => [...rows, { name: "", rpm: 0, tpm: 0 }])}
          >
            {t("key.addModelLimit")}
          </Button>
        </div>
        {apiKey ? (
          <MCPGrantEditor
            value={form.mcp_servers ?? []}
            onChange={(next) => set("mcp_servers", next)}
          />
        ) : null}
      </div>
    </Drawer>
  );
}

// 与服务端目录缓存 TTL 一致，避免展开授权时反复触发上游 tools/list。
const TOOL_CATALOG_STALE_MS = 60_000;

/** MCPGrantEditor 选服务器并逐台勾选工具；空 allowed_tools 表示该服务器全部工具。 */
function MCPGrantEditor({ value, onChange }: { value: KeyMCPServerGrant[]; onChange: (next: KeyMCPServerGrant[]) => void }) {
  const { t } = useI18n();
  const servers = useQuery({
    queryKey: ["mcp-servers"],
    queryFn: () => api<{ mcp_servers: MCPServer[] }>("/admin/mcp/servers"),
  });
  const catalogs = useQueries({
    queries: value.map((grant) => ({
      queryKey: ["mcp-tools", grant.server_id],
      queryFn: () => api<{ tools: MCPTool[] }>("/admin/mcp/servers/" + grant.server_id + "/tools"),
      staleTime: TOOL_CATALOG_STALE_MS,
      retry: false,
    })),
  });

  const toggleServer = (id: number) =>
    onChange(
      value.some((g) => g.server_id === id)
        ? value.filter((g) => g.server_id !== id)
        : [...value, { server_id: id, allowed_tools: [] }],
    );
  const toggleTool = (id: number, name: string) =>
    onChange(
      value.map((g) =>
        g.server_id === id
          ? {
              ...g,
              allowed_tools: g.allowed_tools.includes(name)
                ? g.allowed_tools.filter((v) => v !== name)
                : [...g.allowed_tools, name],
            }
          : g,
      ),
    );

  return (
    <div className="space-y-2">
      <div className="text-sm font-medium text-slate-700">{t("key.mcpServers")}</div>
      {servers.isError ? <p className="text-xs text-red-600">{t("key.mcpToolsFailed")}</p> : null}
      {servers.isSuccess && (servers.data?.mcp_servers ?? []).length === 0 ? (
        <p className="text-xs text-slate-500">{t("key.mcpNoServers")}</p>
      ) : null}
      {(servers.data?.mcp_servers ?? []).map((srv) => {
        const index = value.findIndex((g) => g.server_id === srv.id);
        const grant = value[index];
        const catalog = catalogs[index];
        const tools = (catalog?.data?.tools ?? []).filter((tool) => tool.allowed);
        return (
          <div key={srv.id} className="rounded-md border border-line p-2">
            <label className="flex items-center gap-2 text-sm">
              <input type="checkbox" aria-label={srv.name} checked={grant !== undefined} onChange={() => toggleServer(srv.id)} />
              <span>{srv.name}</span>
              <span className="font-mono text-xs text-slate-500">{srv.prefix}</span>
            </label>
            {grant ? (
              <div className="mt-2 pl-6">
                <div className="mb-1 text-xs text-slate-500">{t("key.mcpToolsHint")}</div>
                {catalog?.isError ? <p className="text-xs text-red-600">{t("key.mcpToolsFailed")}</p> : null}
                {catalog?.isLoading ? <p className="text-xs text-slate-500">{t("key.mcpToolsLoading")}</p> : null}
                {catalog?.isSuccess && tools.length === 0 ? (
                  <p className="text-xs text-slate-500">{t("mcp.noTools")}</p>
                ) : null}
                <div className="space-y-1">
                  {tools.map((tool) => (
                    <label key={tool.name} className="flex items-center gap-2 text-sm" title={tool.description}>
                      <input
                        type="checkbox"
                        aria-label={tool.name}
                        checked={grant.allowed_tools.includes(tool.name)}
                        onChange={() => toggleTool(srv.id, tool.name)}
                      />
                      {tool.name}
                    </label>
                  ))}
                </div>
              </div>
            ) : null}
          </div>
        );
      })}
    </div>
  );
}
