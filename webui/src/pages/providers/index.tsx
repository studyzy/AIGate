import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useMemo, useState } from "react";

import type { Credential, ProviderModel } from "@/api/types";
import { PriceEditor } from "@/components/PriceEditor";
import { ConfirmDialog } from "@/components/ui/Overlay";
import { QueryError } from "@/components/ui/QueryError";
import { useToast } from "@/components/ui/Toast";
import { Badge, Button, EmptyState, Input, PageHeader, Spinner } from "@/components/ui/primitives";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";

import { runBatch } from "./batch";
import { groupByProvider, groupProviderModels, modelConfigInconsistent, priceStatus } from "./groups";
import type { ModelGroup, ProviderGroup } from "./groups";
import { ModelGroupDrawer, ModelVariants } from "./ModelGroupDrawer";
import { ProviderDrawer } from "./ProviderDrawer";

function providerInitials(name: string): string {
  const known: Record<string, string> = {
    openai: "OA", anthropic: "AN", google: "GO", gemini: "GE", azure: "AZ",
    deepseek: "DS", moonshot: "MS", qwen: "QW", zhipu: "ZP", baidu: "BD",
  };
  return known[name.toLowerCase()] ?? (name.slice(0, 2).toUpperCase() || "??");
}

export function ProvidersPage() {
  const { t } = useI18n();
  const toast = useToast();
  const client = useQueryClient();
  const [query, setQuery] = useState("");
  const [expanded, setExpanded] = useState<Set<string>>(new Set());
  const [expandedVariants, setExpandedVariants] = useState<Set<string>>(new Set());
  const [creating, setCreating] = useState(false);
  const [editingProviderKey, setEditingProviderKey] = useState<string | null>(null);
  const [editingGroupKey, setEditingGroupKey] = useState<string | null>(null);
  const [pricingGroupKey, setPricingGroupKey] = useState<string | null>(null);
  const [deletingProviderKey, setDeletingProviderKey] = useState<string | null>(null);
  const [deletingGroupKey, setDeletingGroupKey] = useState<string | null>(null);

  const models = useQuery({ queryKey: ["provider-models"], queryFn: () => api<{ models: ProviderModel[] }>("/admin/provider-models") });
  const credentials = useQuery({
    queryKey: ["credentials"],
    queryFn: () => api<{ credentials: Credential[] }>("/admin/credentials"),
  });

  const credentialName = useMemo(() => {
    const map = new Map<number, string>();
    (credentials.data?.credentials ?? []).forEach((c) => map.set(c.id, c.name));
    return map;
  }, [credentials.data]);
  const credList = credentials.data?.credentials ?? [];

  const groups = useMemo(() => groupByProvider(models.data?.models ?? []), [models.data]);
  const allModelGroups = useMemo(() => groups.flatMap((g) => groupProviderModels(g)), [groups]);
  const editingProvider = editingProviderKey !== null ? (groups.find((g) => g.key === editingProviderKey) ?? null) : null;
  const editingGroup = editingGroupKey ? (allModelGroups.find((mg) => mg.key === editingGroupKey) ?? null) : null;
  const pricingGroup = pricingGroupKey ? (allModelGroups.find((mg) => mg.key === pricingGroupKey) ?? null) : null;
  const deletingProvider = deletingProviderKey ? (groups.find((g) => g.key === deletingProviderKey) ?? null) : null;
  const deletingGroup = deletingGroupKey ? (allModelGroups.find((mg) => mg.key === deletingGroupKey) ?? null) : null;

  const needle = query.trim().toLowerCase();
  const visible = groups.filter(
    (g) =>
      needle === "" ||
      g.key.toLowerCase().includes(needle) ||
      g.models.some((m) => m.model_id.toLowerCase().includes(needle) || m.model_name.toLowerCase().includes(needle)),
  );

  const toggleExpanded = (key: string) =>
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });

  const toggleVariants = (key: string) =>
    setExpandedVariants((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });

  async function deleteProviderModels(target: ProviderGroup) {
    const ids = target.models.map((m) => m.id);
    const { failed, firstError } = await runBatch(ids, (id) => api("/admin/provider-models/" + id, { method: "DELETE" }));
    await client.invalidateQueries({ queryKey: ["provider-models"] });
    setDeletingProviderKey(null);
    if (failed > 0) {
      toast(t("provider.batchFailed", { failed, total: ids.length }) + (firstError ? `: ${firstError}` : ""));
    }
  }

  async function deleteModelGroup(target: ModelGroup) {
    try {
      await api("/admin/provider-model-groups/" + target.rep.id, { method: "DELETE" });
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err));
    }
    await client.invalidateQueries({ queryKey: ["provider-models"] });
    setDeletingGroupKey(null);
  }

  async function setEnabledAll(ids: number[], enabled: boolean) {
    const { failed, firstError } = await runBatch(ids, (id) =>
      api("/admin/provider-models/" + id, { method: "PUT", body: JSON.stringify({ enabled }) }),
    );
    await client.invalidateQueries({ queryKey: ["provider-models"] });
    if (failed > 0) {
      toast(t("provider.batchFailed", { failed, total: ids.length }) + (firstError ? `: ${firstError}` : ""));
    }
  }

  const loading = models.isLoading || credentials.isLoading;

  return (
    <section>
      <PageHeader
        title={t("provider.title")}
        actions={
          <>
            <span className="w-64">
              <Input placeholder={t("provider.search")} value={query} onChange={(e) => setQuery(e.target.value)} />
            </span>
            <Button onClick={() => setCreating(true)}>{t("provider.new")}</Button>
          </>
        }
      />

      {models.isError || credentials.isError ? (
        <QueryError
          error={models.error ?? credentials.error}
          onRetry={() => {
            void models.refetch();
            void credentials.refetch();
          }}
        />
      ) : loading ? (
        <Spinner label={t("common.loading")} />
      ) : visible.length === 0 ? (
        <EmptyState
          title={t("provider.empty")}
          description={t("provider.emptyHint")}
          action={<Button onClick={() => setCreating(true)}>{t("provider.new")}</Button>}
        />
      ) : (
        <div className="overflow-x-auto rounded-xl border border-line bg-surface">
          <div className="grid min-w-[940px] grid-cols-[minmax(220px,1.2fr)_80px_minmax(160px,1fr)_minmax(200px,1fr)_200px] items-center gap-3 border-b border-line bg-surface-muted px-4 py-2 text-xs font-medium uppercase tracking-wide text-slate-500">
            <div>{t("provider.name")}</div>
            <div>{t("provider.models")}</div>
            <div>{t("provider.credential")}</div>
            <div>{t("provider.endpoint")}</div>
            <div className="text-right">{t("common.actions")}</div>
          </div>

          {visible.map((group) => {
            const modelGroups = groupProviderModels(group);
            const isOpen = expanded.has(group.key);
            const ids = group.models.map((m) => m.id);
            const allEnabled = group.models.every((m) => m.enabled);
            const credentialNames = [
              ...new Set(
                group.models.map((m) =>
                  m.credential_id === 0 ? t("provider.noCredential") : (credentialName.get(m.credential_id) ?? ""),
                ),
              ),
            ].filter(Boolean);
            const endpoints = [...new Set(group.models.map((m) => m.url).filter(Boolean))];
            return (
              <div key={group.key} className="border-b border-line last:border-b-0">
                <div
                  className="grid min-w-[940px] grid-cols-[minmax(220px,1.2fr)_80px_minmax(160px,1fr)_minmax(200px,1fr)_200px] items-center gap-3 px-4 py-2.5 hover:bg-surface-raised"
                  data-testid={"provider-row-" + group.key}
                >
                  <button
                    type="button"
                    aria-expanded={isOpen}
                    onClick={() => toggleExpanded(group.key)}
                    className="flex min-w-0 items-center gap-3 rounded-md text-left focus-visible:outline focus-visible:outline-2 focus-visible:outline-blue-400"
                  >
                    <span className="flex h-8 w-8 shrink-0 items-center justify-center rounded-md bg-on-accent text-[11px] font-semibold text-[rgb(var(--slate-900))]">
                      {providerInitials(group.key || "?")}
                    </span>
                    <span className="min-w-0">
                      <span className="block truncate text-sm font-medium">{group.key || t("provider.unnamed")}</span>
                      <span className="block truncate text-xs text-slate-500">
                        {[...new Set(group.models.map((m) => m.protocol_type))].join(", ")}
                      </span>
                    </span>
                  </button>
                  <div><Badge>{modelGroups.length}</Badge></div>
                  <div className="truncate text-xs text-slate-600">{credentialNames.join(", ") || "—"}</div>
                  <div className="truncate font-mono text-xs text-slate-500" title={endpoints.join("\n")}>
                    {endpoints[0] ?? "—"}
                    {endpoints.length > 1 ? " +" + (endpoints.length - 1) : ""}
                  </div>
                  <div className="flex items-center justify-end gap-1">
                    <button
                      type="button"
                      className="rounded-md px-2 py-1 text-xs text-slate-600 hover:bg-surface-raised"
                      onClick={() => void setEnabledAll(ids, !allEnabled)}
                    >
                      {allEnabled ? t("provider.disableAll") : t("provider.enableAll")}
                    </button>
                    <Button variant="ghost" onClick={() => setEditingProviderKey(group.key)}>{t("common.edit")}</Button>
                    <Button variant="ghost" className="text-red-600" onClick={() => setDeletingProviderKey(group.key)}>
                      {t("common.delete")}
                    </Button>
                  </div>
                </div>

                {isOpen ? (
                  <div className="border-t border-line bg-surface-muted/60 px-4 py-3">
                    <div className="space-y-1">
                      {modelGroups.map((mg) => {
                        const price = priceStatus(mg.rows);
                        const variantsOpen = expandedVariants.has(mg.key);
                        const rep = mg.rep;
                        const enabledCount = mg.rows.filter((r) => r.enabled).length;
                        const allEnabled = enabledCount === mg.rows.length;
                        return (
                          <div key={mg.key}>
                            <div
                              className="grid min-w-[1100px] grid-cols-[minmax(200px,1.2fr)_150px_minmax(120px,0.7fr)_minmax(170px,1fr)_380px] items-center gap-3 rounded-lg bg-surface px-3 py-2 text-sm"
                              data-testid={"model-row-" + mg.modelId}
                            >
                              <div className="min-w-0">
                                <div className="flex items-center gap-2">
                                  <span className="truncate font-medium">{rep.model_name}</span>
                                  {modelConfigInconsistent(mg.rows) ? (
                                    <Badge tone="amber">{t("model.inconsistent")}</Badge>
                                  ) : null}
                                </div>
                                <div className="truncate font-mono text-xs text-slate-500">{mg.modelId}</div>
                                <div className="truncate text-xs text-slate-500">
                                  {t("provider.capabilitiesSummary", {
                                    context: rep.context_window > 0 ? rep.context_window : "—",
                                    output: rep.max_output_tokens > 0 ? rep.max_output_tokens : "—",
                                    efforts: rep.effort_levels.join(",") || "—",
                                  })}
                                </div>
                              </div>
                              <div className="flex items-center gap-1">
                                <Badge>{t("provider.variantCount", { count: mg.rows.length })}</Badge>
                                <Badge tone={allEnabled ? "green" : "amber"}>
                                  <span data-testid="model-enabled-summary">{enabledCount + "/" + mg.rows.length}</span>
                                </Badge>
                              </div>
                              <div className="truncate text-xs" data-testid="model-price-status">
                                {price.kind === "ok" ? (
                                  <Badge tone="green">{price.currency}</Badge>
                                ) : price.kind === "missing" ? (
                                  <span className="text-amber-600">{t("model.priceStatus.missing")}</span>
                                ) : (
                                  <Badge tone="amber">{t("model.priceInconsistent")}</Badge>
                                )}
                              </div>
                              <div className="truncate font-mono text-xs text-slate-500" title={rep.url}>
                                {rep.url}
                              </div>
                              <div className="flex justify-end gap-1">
                                <Button
                                  variant="ghost"
                                  onClick={() => void setEnabledAll(mg.rows.map((r) => r.id), !allEnabled)}
                                >
                                  {allEnabled ? t("provider.disableAll") : t("provider.enableAll")}
                                </Button>
                                <Button
                                  variant="ghost"
                                  aria-expanded={variantsOpen}
                                  onClick={() => toggleVariants(mg.key)}
                                >
                                  {variantsOpen ? t("common.collapse") : t("common.expand")}
                                </Button>
                                <Button variant="ghost" onClick={() => setEditingGroupKey(mg.key)}>
                                  {t("common.edit")}
                                </Button>
                                <Button variant="ghost" onClick={() => setPricingGroupKey(mg.key)}>
                                  {t("price.title")}
                                </Button>
                                <Button
                                  variant="ghost"
                                  className="text-red-600"
                                  onClick={() => setDeletingGroupKey(mg.key)}
                                >
                                  {t("common.delete")}
                                </Button>
                              </div>
                            </div>
                            {variantsOpen ? (
                              <div className="mt-1 rounded-lg border border-line bg-surface p-3">
                                <ModelVariants group={mg} credentials={credList} />
                              </div>
                            ) : null}
                          </div>
                        );
                      })}
                    </div>
                  </div>
                ) : null}
              </div>
            );
          })}
        </div>
      )}

      {creating || editingProvider ? (
        <ProviderDrawer
          key={editingProviderKey ?? "new"}
          group={creating ? null : editingProvider}
          onClose={() => {
            setCreating(false);
            setEditingProviderKey(null);
          }}
        />
      ) : null}

      {editingGroup ? (
        <ModelGroupDrawer
          key={editingGroup.key}
          group={editingGroup}
          credentials={credList}
          onClose={() => setEditingGroupKey(null)}
        />
      ) : null}

      {pricingGroup ? (
        <PriceEditor
          key={pricingGroup.key}
          model={pricingGroup.rep}
          onClose={() => {
            setPricingGroupKey(null);
            void client.invalidateQueries({ queryKey: ["provider-models"] });
          }}
        />
      ) : null}

      <ConfirmDialog
        open={deletingGroup !== null}
        title={t("common.delete")}
        description={deletingGroup ? deletingGroup.rep.model_name : undefined}
        danger
        onCancel={() => setDeletingGroupKey(null)}
        onConfirm={() => deletingGroup && void deleteModelGroup(deletingGroup)}
      />
      <ConfirmDialog
        open={deletingProvider !== null}
        title={t("provider.deleteConfirm", { count: deletingProvider?.models.length ?? 0 })}
        description={deletingProvider?.key}
        danger
        onCancel={() => setDeletingProviderKey(null)}
        onConfirm={() => deletingProvider && void deleteProviderModels(deletingProvider)}
      />
    </section>
  );
}
