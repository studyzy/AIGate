import { useQueries, useQuery } from "@tanstack/react-query";
import { useState } from "react";

import type { MCPConnectionTest, MCPServer, MCPTool } from "@/api/types";
import { useToast } from "@/components/ui/Toast";
import { ConfirmDialog } from "@/components/ui/Overlay";
import { Table, type Column } from "@/components/ui/Table";
import { QueryError } from "@/components/ui/QueryError";
import { Badge, Button, EmptyState, PageHeader, Spinner } from "@/components/ui/primitives";
import { useApiMutation } from "@/hooks/useApiMutation";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";

import { MCPServerDrawer } from "./drawer";

// 与服务端 catalogTTL 保持一致，避免列表渲染反复触发上游 tools/list。
const TOOL_CATALOG_STALE_MS = 60_000;

export function MCPPage() {
  const { t } = useI18n();
  const toast = useToast();
  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<MCPServer | null>(null);
  const [deleting, setDeleting] = useState<MCPServer | null>(null);

  const list = useQuery({
    queryKey: ["mcp-servers"],
    queryFn: () => api<{ mcp_servers: MCPServer[] }>("/admin/mcp/servers"),
  });
  // 列表响应没有 tool_count 字段：按服务器懒拉完整工具目录取数量，不拿白名单长度冒充。
  const catalogs = useQueries({
    queries: (list.data?.mcp_servers ?? []).map((srv) => ({
      queryKey: ["mcp-tools", srv.id],
      queryFn: () => api<{ tools: MCPTool[] }>("/admin/mcp/servers/" + srv.id + "/tools"),
      staleTime: TOOL_CATALOG_STALE_MS,
      retry: false,
    })),
  });
  const toolCount = new Map<number, number>();
  (list.data?.mcp_servers ?? []).forEach((srv, index) => {
    const count = catalogs[index]?.data?.tools.length;
    if (count !== undefined) toolCount.set(srv.id, count);
  });

  const remove = useApiMutation([["mcp-servers"]], (id: number) => api("/admin/mcp/servers/" + id, { method: "DELETE" }), {
    onSuccess: () => setDeleting(null),
  });
  const toggle = useApiMutation([["mcp-servers"]], (srv: MCPServer) =>
    api("/admin/mcp/servers/" + srv.id, { method: "PUT", body: JSON.stringify({ enabled: !srv.enabled }) }));
  const test = useApiMutation([], (id: number) =>
    api<MCPConnectionTest>("/admin/mcp/servers/" + id + "/test", { method: "POST" }), {
    onSuccess: (res) => {
      toast(
        res.ok ? t("mcp.testOk", { ms: res.latency_ms, count: res.tool_count }) : [t("mcp.testFailed"), res.message || res.error_kind].filter(Boolean).join(": "),
        res.ok ? "success" : "error",
      );
    },
  });

  const columns: Column<MCPServer>[] = [
    { key: "name", header: t("mcp.name"), render: (s) => <span className="font-medium">{s.name}</span> },
    { key: "alias", header: t("mcp.alias"), render: (s) => s.alias || "—" },
    { key: "transport", header: t("mcp.transport"), render: (s) => <Badge>{s.transport}</Badge> },
    { key: "url", header: t("mcp.url"), render: (s) => <span className="font-mono text-xs">{s.url}</span> },
    {
      key: "tools",
      header: t("mcp.tools"),
      render: (s) => <span data-testid={"mcp-tools-" + s.id}>{toolCount.get(s.id) ?? "—"}</span>,
    },
    {
      key: "status",
      header: t("mcp.status"),
      render: (s) => (
        <div className="flex items-center gap-2">
          {s.enabled ? <Badge tone="green">{t("common.enabled")}</Badge> : <Badge>{t("common.disabled")}</Badge>}
          <Button variant="ghost" onClick={() => toggle.mutate(s)} disabled={toggle.isPending}>
            {s.enabled ? t("mcp.disable") : t("mcp.enable")}
          </Button>
        </div>
      ),
    },
    {
      key: "actions",
      header: t("common.actions"),
      render: (s) => (
        <div className="flex gap-1">
          <Button variant="ghost" onClick={() => test.mutate(s.id)} disabled={test.isPending}>
            {t("mcp.test")}
          </Button>
          <Button variant="ghost" onClick={() => setEditing(s)}>
            {t("common.edit")}
          </Button>
          <Button variant="ghost" className="text-red-600" onClick={() => setDeleting(s)}>
            {t("common.delete")}
          </Button>
        </div>
      ),
    },
  ];

  return (
    <section>
      <PageHeader title={t("mcp.title")} actions={<Button onClick={() => setCreating(true)}>{t("mcp.new")}</Button>} />
      {list.isError ? (
        <QueryError error={list.error} onRetry={() => void list.refetch()} />
      ) : list.isLoading ? (
        <Spinner label={t("common.loading")} />
      ) : (
        <Table
          columns={columns}
          rows={list.data?.mcp_servers ?? []}
          rowKey={(s) => s.id}
          empty={
            <EmptyState
              title={t("mcp.emptyTitle")}
              description={t("mcp.emptyHint")}
            />
          }
        />
      )}

      {creating || editing ? (
        <MCPServerDrawer
          server={editing}
          onClose={() => {
            setCreating(false);
            setEditing(null);
          }}
        />
      ) : null}

      <ConfirmDialog
        open={deleting !== null}
        title={t("mcp.deleteConfirm")}
        description={deleting?.name}
        danger
        busy={remove.isPending}
        onCancel={() => setDeleting(null)}
        onConfirm={() => deleting && remove.mutate(deleting.id)}
      />
    </section>
  );
}
