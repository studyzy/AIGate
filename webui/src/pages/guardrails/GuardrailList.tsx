import { useState } from "react";

import { guardrailApi, guardrailKeys, useGuardrails, type Guardrail } from "@/api/guardrails";
import { ConfirmDialog } from "@/components/ui/Overlay";
import { QueryError } from "@/components/ui/QueryError";
import { Table, type Column } from "@/components/ui/Table";
import { Badge, Button, EmptyState, Spinner } from "@/components/ui/primitives";
import { useApiMutation } from "@/hooks/useApiMutation";
import { useI18n } from "@/i18n";

/** 降级高亮：运行态与存储态不一致、或带降级原因时，用 amber 标出有效模式。 */
export function isDowngraded(guardrail: Guardrail): boolean {
  const runtime = guardrail.runtime;
  if (!runtime) return false;
  return Boolean(runtime.downgrade_reason) ||
    Boolean(runtime.effective_stream_mode && runtime.effective_stream_mode !== guardrail.stream_mode);
}

/** 模板实例化结果的两组渲染；Task 21 的模板接口上线后由页面接入，此处先具备可复用视图。 */
export interface TemplateResult {
  name: string;
  status: "created" | "skipped";
  reason?: string;
}

export function TemplateResultList({ results }: { results: TemplateResult[] }) {
  const { t } = useI18n();
  return (
    <div className="space-y-3">
      {(["created", "skipped"] as const).map((status) => (
        <div key={status}>
          <div className="mb-1 text-sm font-medium text-slate-700">
            {t(status === "created" ? "guardrail.template.created" : "guardrail.template.skipped")}
          </div>
          <ul className="rounded-md border border-slate-200 p-2 text-sm">
            {results.filter((item) => item.status === status).map((item) => (
              <li key={item.status + ":" + item.name}>
                {item.name}
                {item.reason ? " · " + item.reason : ""}
              </li>
            ))}
          </ul>
        </div>
      ))}
    </div>
  );
}

export function GuardrailList({
  onCreate,
  onEdit,
}: {
  onCreate: () => void;
  onEdit: (guardrail: Guardrail) => void;
}) {
  const { t } = useI18n();
  const list = useGuardrails();
  const [deleting, setDeleting] = useState<Guardrail | null>(null);

  const toggle = useApiMutation(
    [guardrailKeys.all],
    (vars: { id: number; enabled: boolean }) => guardrailApi.toggle(vars.id, vars.enabled),
    { successKey: "common.saved" },
  );
  const remove = useApiMutation([guardrailKeys.all], (id: number) => guardrailApi.remove(id), {
    onSuccess: () => setDeleting(null),
  });

  const columns: Column<Guardrail>[] = [
    { key: "name", header: t("guardrail.name"), render: (g) => <span className="font-medium">{g.name}</span> },
    { key: "kind", header: t("guardrail.kind"), render: (g) => g.kind },
    { key: "events", header: t("guardrail.events"), render: (g) => (g.event_hooks ?? []).join(", ") },
    { key: "action", header: t("guardrail.action"), render: (g) => g.action },
    { key: "failure", header: t("guardrail.failureMode"), render: (g) => g.failure_mode },
    {
      key: "enabled",
      header: t("common.enabled"),
      render: (g) => (
        <label className="flex items-center gap-2 text-sm" title={t("guardrail.enabledNote")}>
          <input
            type="checkbox"
            aria-label={t("common.enabled") + " · " + g.name}
            checked={g.enabled}
            disabled={toggle.isPending}
            onChange={(e) => toggle.mutate({ id: g.id, enabled: e.target.checked })}
          />
          {g.enabled ? <Badge tone="green">{t("common.enabled")}</Badge> : <Badge>{t("common.disabled")}</Badge>}
        </label>
      ),
    },
    { key: "bindings", header: t("guardrail.bindingCount"), render: (g) => String((g.bindings ?? []).length) },
    {
      key: "lastError",
      header: t("guardrail.lastError"),
      render: (g) =>
        g.runtime?.last_error ? <span className="text-xs text-red-600">{g.runtime.last_error}</span> : "—",
    },
    {
      key: "effectiveStreamMode",
      header: t("guardrail.effectiveStreamMode"),
      render: (g) =>
        isDowngraded(g) ? (
          <span className="rounded-md bg-amber-50 px-2 py-1 text-xs text-amber-700" data-testid="runtime-downgrade">
            <Badge tone="amber">{g.runtime.effective_stream_mode}</Badge>
            <span className="ml-1">{g.runtime.downgrade_reason || t("guardrail.downgrade")}</span>
          </span>
        ) : (
          <span>{g.runtime?.effective_stream_mode || "—"}</span>
        ),
    },
    {
      key: "actions",
      header: t("common.actions"),
      render: (g) => (
        <div className="flex gap-1">
          <Button variant="ghost" onClick={() => onEdit(g)}>
            {t("common.edit")}
          </Button>
          <Button variant="ghost" className="text-red-600" onClick={() => setDeleting(g)}>
            {t("common.delete")}
          </Button>
        </div>
      ),
    },
  ];

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="text-xs text-slate-500">{t("guardrail.enabledNote")}</p>
        <Button onClick={onCreate}>{t("guardrail.new")}</Button>
      </div>
      <p className="text-xs text-slate-500">{t("guardrail.runtimeNote")}</p>
      {list.isError ? (
        <QueryError error={list.error} onRetry={() => void list.refetch()} />
      ) : list.isLoading ? (
        <Spinner label={t("common.loading")} />
      ) : (
        <Table
          columns={columns}
          rows={list.data?.items ?? []}
          rowKey={(g) => g.id}
          empty={<EmptyState title={t("guardrail.emptyTitle")} />}
        />
      )}
      <ConfirmDialog
        open={deleting !== null}
        title={t("common.deleteConfirm")}
        description={deleting?.name}
        danger
        busy={remove.isPending}
        onCancel={() => setDeleting(null)}
        onConfirm={() => deleting && remove.mutate(deleting.id)}
      />
    </div>
  );
}
