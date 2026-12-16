import { useState } from "react";
import { useSearchParams } from "react-router-dom";

import { useGuardrails, useRun, useRuns, type GuardrailRun, type GuardrailRunFilter } from "@/api/guardrails";
import { Drawer } from "@/components/ui/Overlay";
import { QueryError } from "@/components/ui/QueryError";
import { Table, type Column } from "@/components/ui/Table";
import { Badge, Button, EmptyState, Field, Input, Select, Spinner } from "@/components/ui/primitives";
import { useI18n } from "@/i18n";
import { formatDateTime, formatLatency, formatNumber } from "@/lib/format";

const PAGE_SIZE = 20;
const ACTIONS = ["allow", "flag", "mask", "block", "log"];

type FilterKey = Exclude<keyof GuardrailRunFilter, "page" | "page_size">;

// 列表接口的时间边界只认 YYYY-MM-DD 或 RFC3339；与请求日志页同一口径。
function timeBound(value: string): string {
  if (!value || !value.includes("T")) return value;
  const d = new Date(value);
  return Number.isNaN(d.getTime()) ? value : d.toISOString();
}

export function RunList() {
  const { t } = useI18n();
  const [params, setParams] = useSearchParams();
  const rawPage = Number(params.get("page") ?? "1");
  const page = Number.isFinite(rawPage) && rawPage >= 1 ? Math.floor(rawPage) : 1;
  const [expanded, setExpanded] = useState<number | null>(null);

  const filter: GuardrailRunFilter = {
    request_id: params.get("request_id") ?? "",
    guardrail_id: params.get("guardrail_id") ?? "",
    action: params.get("action") ?? "",
    start: params.get("start") ?? "",
    end: params.get("end") ?? "",
    page: String(page),
    page_size: String(PAGE_SIZE),
  };
  // datetime-local 的边界在进 queryKey 与请求前统一转成 RFC3339，与请求日志页同口径。
  const queryFilter: GuardrailRunFilter = {
    ...filter,
    start: timeBound(filter.start ?? ""),
    end: timeBound(filter.end ?? ""),
  };
  const runs = useRuns(queryFilter);
  const guardrails = useGuardrails();
  const detail = useRun(expanded);

  function patch(next: Record<string, string>) {
    const merged = new URLSearchParams(params);
    Object.entries(next).forEach(([k, v]) => (v === "" ? merged.delete(k) : merged.set(k, v)));
    setParams(merged, { replace: true });
  }

  function setFilter(key: FilterKey, value: string) {
    patch({ [key]: value, page: "1" });
  }

  // 响应包裹键是 runs，不是 items（对齐 internal/admin/guardrails.go 的 handleGuardrailRuns）。
  const rows = runs.data?.runs ?? [];
  const total = runs.data?.total ?? 0;

  const columns: Column<GuardrailRun>[] = [
    { key: "time", header: t("guardrail.runs.time"), render: (r) => formatDateTime(r.created_at) },
    { key: "request", header: t("guardrail.runs.requestId"), render: (r) => <span className="font-mono text-xs">{r.request_id || "—"}</span> },
    { key: "guardrail", header: t("guardrail.runs.guardrail"), render: (r) => r.guardrail_name || String(r.guardrail_id) },
    { key: "kind", header: t("guardrail.kind"), render: (r) => r.kind },
    { key: "stage", header: t("guardrail.runs.stage"), render: (r) => r.stage },
    {
      key: "action",
      header: t("guardrail.runs.action"),
      render: (r) => <Badge tone={r.action === "block" ? "red" : r.action === "mask" || r.action === "flag" ? "amber" : "slate"}>{r.action}</Badge>,
    },
    { key: "latency", header: t("guardrail.runs.latency"), render: (r) => formatLatency(r.latency_ms) },
    {
      key: "actions",
      header: t("common.actions"),
      render: (r) => (
        <Button variant="ghost" onClick={() => setExpanded(r.id)}>
          {t("requestLogs.details")}
        </Button>
      ),
    },
  ];

  return (
    <div className="space-y-3">
      <div className="grid grid-cols-2 gap-3 rounded-xl border border-slate-200 bg-white p-4 md:grid-cols-3">
        <Field label={t("guardrail.runs.requestId")}>
          <Input value={filter.request_id} onChange={(e) => setFilter("request_id", e.target.value)} />
        </Field>
        <Field label={t("guardrail.runs.guardrail")}>
          <Select value={filter.guardrail_id} onChange={(e) => setFilter("guardrail_id", e.target.value)}>
            <option value="">{t("guardrail.runs.allGuardrails")}</option>
            {(guardrails.data?.items ?? []).map((g) => (
              <option key={g.id} value={g.id}>
                {g.name} (#{g.id})
              </option>
            ))}
          </Select>
        </Field>
        <Field label={t("guardrail.runs.action")}>
          <Select value={filter.action} onChange={(e) => setFilter("action", e.target.value)}>
            <option value="">{t("guardrail.runs.allActions")}</option>
            {ACTIONS.map((action) => (
              <option key={action} value={action}>
                {action}
              </option>
            ))}
          </Select>
        </Field>
        <Field label={t("guardrail.runs.start")}>
          <Input type="datetime-local" value={filter.start} onChange={(e) => setFilter("start", e.target.value)} />
        </Field>
        <Field label={t("guardrail.runs.end")}>
          <Input type="datetime-local" value={filter.end} onChange={(e) => setFilter("end", e.target.value)} />
        </Field>
      </div>

      {runs.isError ? (
        <QueryError error={runs.error} onRetry={() => void runs.refetch()} />
      ) : runs.isLoading ? (
        <Spinner label={t("common.loading")} />
      ) : (
        <>
          <Table
            columns={columns}
            rows={rows}
            rowKey={(r) => r.id}
            empty={<EmptyState title={t("guardrail.runs.emptyTitle")} />}
          />
          <div className="flex items-center justify-between text-sm text-slate-600">
            <span>
              {formatNumber(total)} · {page}/{Math.max(1, Math.ceil(total / PAGE_SIZE))}
            </span>
            <div className="flex gap-2">
              <Button variant="secondary" disabled={page <= 1} onClick={() => patch({ page: String(page - 1) })}>
                {t("usage.prev")}
              </Button>
              <Button
                variant="secondary"
                disabled={page * PAGE_SIZE >= total}
                onClick={() => patch({ page: String(page + 1) })}
              >
                {t("usage.next")}
              </Button>
            </div>
          </div>
        </>
      )}

      <Drawer
        open={expanded !== null}
        title={t("guardrail.runs.detail")}
        onClose={() => setExpanded(null)}
      >
        {detail.isError ? (
          <QueryError error={detail.error} onRetry={() => void detail.refetch()} />
        ) : detail.isLoading ? (
          <Spinner label={t("common.loading")} />
        ) : (
          <pre className="overflow-auto whitespace-pre-wrap break-all rounded-md bg-code p-3 text-xs text-[rgb(var(--code-fg))]">
            {JSON.stringify(detail.data?.detail ?? {}, null, 2)}
          </pre>
        )}
      </Drawer>
    </div>
  );
}
