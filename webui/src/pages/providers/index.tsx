import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useMemo, useState } from "react";

import type { ConnectivityResult, Credential, ProviderModel, SecretItem } from "@/api/types";
import { PriceEditor } from "@/components/PriceEditor";
import { ConfirmDialog, Drawer } from "@/components/ui/Overlay";
import { QueryError } from "@/components/ui/QueryError";
import { useToast } from "@/components/ui/Toast";
import { Badge, Button, EmptyState, ErrorText, Field, Input, PageHeader, Select, Spinner } from "@/components/ui/primitives";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";
import { parseTokenCount } from "@/lib/tokens";

type ProviderGroup = { key: string; models: ProviderModel[] };

// PendingModel 是手动添加、尚未保存的模型：能力参数在加入列表时就已解析成整数。
type PendingModel = {
  modelId: string;
  modelName: string;
  contextWindow: number;
  maxOutputTokens: number;
  supportsImage: boolean;
  effortLevels: string[];
};

// ExistingModelDraft 是「现有模型」行的编辑草稿：能力参数用字符串承接，保存时才解析。
type ExistingModelDraft = {
  modelName: string;
  quotaDay: number;
  rpmLimit: number;
  tpmLimit: number;
  enabled: boolean;
  capabilities: CapabilityValues;
};

function draftFromModel(model: ProviderModel): ExistingModelDraft {
  return {
    modelName: model.model_name,
    quotaDay: model.quota_day,
    rpmLimit: model.rpm_limit,
    tpmLimit: model.tpm_limit,
    enabled: model.enabled,
    capabilities: {
      contextWindow: model.context_window > 0 ? String(model.context_window) : "",
      maxOutputTokens: model.max_output_tokens > 0 ? String(model.max_output_tokens) : "",
      supportsImage: model.supports_image,
      effortLevels: model.effort_levels,
    },
  };
}

/**
 * draftEqualsModel 判断这一行是否被真正改过：没改过的行不写任何字段，
 * 避免「只改供应商名」把别处（另一个管理员/另一个标签页）更新的模型字段回滚成旧快照。
 */
function draftEqualsModel(draft: ExistingModelDraft, model: ProviderModel): boolean {
  const base = draftFromModel(model);
  return (
    draft.modelName === base.modelName &&
    draft.quotaDay === base.quotaDay &&
    draft.rpmLimit === base.rpmLimit &&
    draft.tpmLimit === base.tpmLimit &&
    draft.enabled === base.enabled &&
    draft.capabilities.contextWindow === base.capabilities.contextWindow &&
    draft.capabilities.maxOutputTokens === base.capabilities.maxOutputTokens &&
    draft.capabilities.supportsImage === base.capabilities.supportsImage &&
    draft.capabilities.effortLevels.join(",") === base.capabilities.effortLevels.join(",")
  );
}

// MAX_AUTO_SELECT 是「拉取模型」后默认勾选的上限：超过就一个都不勾，避免一次点出上百个请求。
const MAX_AUTO_SELECT = 20;

/** runBatch 串行执行并收集失败数：批量操作要能告诉调用方「几项没成功」，而不是静默半途而废。 */
async function runBatch<T>(items: T[], fn: (item: T) => Promise<unknown>): Promise<number> {
  let failed = 0;
  for (const item of items) {
    try {
      await fn(item);
    } catch {
      failed += 1;
    }
  }
  return failed;
}
// DiscoveredModel 是上游模型列表解析后的能力真值形状，字段名与 POST /admin/provider-models 一致。
type DiscoveredModel = {
  id: string;
  name?: string;
  context_window?: number;
  max_output_tokens?: number;
  supports_image?: boolean;
  effort_levels?: string[];
};
type DiscoverResult = {
  ok: boolean;
  models?: string[];
  model_info?: DiscoveredModel[];
  error_kind?: string;
  message?: string;
};

/** 厂商只是模型上的字符串字段，分组全部在前端按 provider 归并。 */
function groupByProvider(models: ProviderModel[]): ProviderGroup[] {
  const groups = new Map<string, ProviderModel[]>();
  for (const model of models) {
    const key = model.provider.trim();
    groups.set(key, [...(groups.get(key) ?? []), model]);
  }
  return [...groups.entries()].map(([key, list]) => ({ key, models: list })).sort((a, b) => a.key.localeCompare(b.key));
}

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
  const [editing, setEditing] = useState<ProviderGroup | null>(null);
  const [creating, setCreating] = useState(false);
  const [editingModel, setEditingModel] = useState<ProviderModel | null>(null);
  const [pricingModel, setPricingModel] = useState<ProviderModel | null>(null);
  const [deletingModel, setDeletingModel] = useState<ProviderModel | null>(null);
  const [deletingProvider, setDeletingProvider] = useState<ProviderGroup | null>(null);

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

  const groups = useMemo(() => groupByProvider(models.data?.models ?? []), [models.data]);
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

  async function deleteModels(ids: number[]) {
    const failed = await runBatch(ids, (id) => api("/admin/provider-models/" + id, { method: "DELETE" }));
    await client.invalidateQueries({ queryKey: ["provider-models"] });
    setDeletingModel(null);
    setDeletingProvider(null);
    if (failed > 0) toast(t("provider.batchFailed", { failed, total: ids.length }));
  }

  async function setEnabledAll(ids: number[], enabled: boolean) {
    const failed = await runBatch(ids, (id) =>
      api("/admin/provider-models/" + id, { method: "PUT", body: JSON.stringify({ enabled }) }),
    );
    await client.invalidateQueries({ queryKey: ["provider-models"] });
    if (failed > 0) toast(t("provider.batchFailed", { failed, total: ids.length }));
  }

  async function test(id: number) {
    try {
      const res = await api<ConnectivityResult>("/admin/provider-models/" + id + "/connectivity", { method: "POST" });
      if (res.ok) {
        const parts = [t("model.testOk", { ms: res.latency_ms ?? 0 })];
        if (res.reply) parts.push(t("model.testReply", { reply: res.reply }));
        if (res.upstream_id) parts.push(res.upstream_model ? res.upstream_model + " · " + res.upstream_id : res.upstream_id);
        toast(parts.join(" · "), "success");
      } else {
        toast(res.message ?? res.error_kind ?? t("usage.status"));
      }
    } catch (err) {
      toast(err instanceof Error ? err.message : String(err));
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
        <EmptyState title={t("provider.empty")} description={t("provider.emptyHint")} />
      ) : (
        <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white">
          <div className="grid min-w-[840px] grid-cols-[minmax(220px,1.2fr)_80px_minmax(160px,1fr)_minmax(200px,1fr)_160px] items-center gap-3 border-b border-slate-200 bg-slate-50 px-4 py-2 text-xs font-medium uppercase tracking-wide text-slate-500">
            <div>{t("provider.name")}</div>
            <div>{t("provider.models")}</div>
            <div>{t("provider.credential")}</div>
            <div>{t("provider.endpoint")}</div>
            <div className="text-right">{t("common.actions")}</div>
          </div>

          {visible.map((group) => {
            const isOpen = expanded.has(group.key);
            const ids = group.models.map((m) => m.id);
            const allEnabled = group.models.every((m) => m.enabled);
            const credentialNames = [...new Set(group.models.map((m) => credentialName.get(m.credential_id) ?? "").filter(Boolean))];
            const endpoints = [...new Set(group.models.map((m) => m.url).filter(Boolean))];
            return (
              <div key={group.key} className="border-b border-slate-100 last:border-b-0">
                <div
                  className="grid min-w-[840px] grid-cols-[minmax(220px,1.2fr)_80px_minmax(160px,1fr)_minmax(200px,1fr)_160px] items-center gap-3 px-4 py-2.5 hover:bg-slate-50"
                  data-testid={"provider-row-" + group.key}
                >
                  <button
                    type="button"
                    aria-expanded={isOpen}
                    onClick={() => toggleExpanded(group.key)}
                    className="flex min-w-0 items-center gap-3 rounded-md text-left focus-visible:outline focus-visible:outline-2 focus-visible:outline-blue-500"
                  >
                    <span className="flex h-8 w-8 shrink-0 items-center justify-center rounded-md bg-slate-900 text-[11px] font-semibold text-white">
                      {providerInitials(group.key || "?")}
                    </span>
                    <span className="min-w-0">
                      <span className="block truncate text-sm font-medium">{group.key || t("provider.unnamed")}</span>
                      <span className="block truncate text-xs text-slate-500">
                        {[...new Set(group.models.map((m) => m.model_type))].join(", ")}
                      </span>
                    </span>
                  </button>
                  <div><Badge>{group.models.length}</Badge></div>
                  <div className="truncate text-xs text-slate-600">{credentialNames.join(", ") || "—"}</div>
                  <div className="truncate font-mono text-xs text-slate-500" title={endpoints.join("\n")}>
                    {endpoints[0] ?? "—"}
                    {endpoints.length > 1 ? " +" + (endpoints.length - 1) : ""}
                  </div>
                  <div className="flex items-center justify-end gap-1">
                    <button
                      type="button"
                      className="rounded-md px-2 py-1 text-xs text-slate-600 hover:bg-slate-100"
                      onClick={() => void setEnabledAll(ids, !allEnabled)}
                    >
                      {allEnabled ? t("common.disabled") : t("common.enabled")}
                    </button>
                    <Button variant="ghost" onClick={() => setEditing(group)}>{t("common.edit")}</Button>
                    <Button variant="ghost" className="text-red-600" onClick={() => setDeletingProvider(group)}>
                      {t("common.delete")}
                    </Button>
                  </div>
                </div>

                {isOpen ? (
                  <div className="border-t border-slate-100 bg-slate-50/60 px-4 py-3">
                    <div className="space-y-1">
                      {group.models.map((model) => (
                        <div
                          key={model.id}
                          className="grid min-w-[980px] grid-cols-[minmax(160px,1.2fr)_minmax(90px,0.7fr)_80px_minmax(170px,1fr)_minmax(180px,1fr)_330px] items-center gap-3 rounded-lg bg-white px-3 py-2 text-sm"
                          data-testid={"model-row-" + model.model_id}
                        >
                          <div className="min-w-0">
                            <div className="truncate font-medium">{model.model_name}</div>
                            <div className="truncate font-mono text-xs text-slate-500">{model.model_id}</div>
                          </div>
                          <div className="truncate text-xs text-slate-600">{credentialName.get(model.credential_id) ?? "—"}</div>
                          <div>
                            {model.enabled ? <Badge tone="green">{t("common.enabled")}</Badge> : <Badge>{t("common.disabled")}</Badge>}
                          </div>
                          <div className="truncate text-xs" data-testid="model-price-status">
                            {/* 币种以价目快照为准：快照自带币种，模型币种为空也能正常计价。 */}
                            {model.current_price ? (
                              <Badge tone="green">{model.current_price.currency}</Badge>
                            ) : (
                              <span className="text-amber-600">{t("model.priceStatus.missing")}</span>
                            )}
                          </div>
                          <div className="truncate font-mono text-xs text-slate-500" title={model.url}>{model.url}</div>
                          <div className="flex justify-end gap-1">
                            <Button variant="ghost" onClick={() => void test(model.id)}>{t("model.test")}</Button>
                            <Button variant="ghost" onClick={() => setPricingModel(model)}>{t("price.title")}</Button>
                            <Button variant="ghost" onClick={() => setEditingModel(model)}>{t("common.edit")}</Button>
                            <Button variant="ghost" className="text-red-600" onClick={() => setDeletingModel(model)}>
                              {t("common.delete")}
                            </Button>
                          </div>
                        </div>
                      ))}
                    </div>
                  </div>
                ) : null}
              </div>
            );
          })}
        </div>
      )}

      {creating || editing ? (
        <ProviderDrawer
          group={editing}
          onClose={() => {
            setCreating(false);
            setEditing(null);
          }}
        />
      ) : null}

      {editingModel ? <ModelDrawer model={editingModel} onClose={() => setEditingModel(null)} /> : null}

      {pricingModel ? (
        <PriceEditor
          model={pricingModel}
          onClose={() => {
            setPricingModel(null);
            void client.invalidateQueries({ queryKey: ["provider-models"] });
          }}
        />
      ) : null}

      <ConfirmDialog
        open={deletingModel !== null}
        title={t("common.delete")}
        description={deletingModel ? deletingModel.model_name : undefined}
        danger
        onCancel={() => setDeletingModel(null)}
        onConfirm={() => deletingModel && void deleteModels([deletingModel.id])}
      />
      <ConfirmDialog
        open={deletingProvider !== null}
        title={t("provider.deleteConfirm", { count: deletingProvider?.models.length ?? 0 })}
        description={deletingProvider?.key}
        danger
        onCancel={() => setDeletingProvider(null)}
        onConfirm={() => deletingProvider && void deleteModels(deletingProvider.models.map((m) => m.id))}
      />
    </section>
  );
}

function ProviderDrawer({ group, onClose }: { group: ProviderGroup | null; onClose: () => void }) {
  const { t } = useI18n();
  const toast = useToast();
  const client = useQueryClient();

  const first = group?.models[0];
  const credentialID = useMemo(() => {
    const ids = new Set((group?.models ?? []).map((m) => m.credential_id).filter((id) => id > 0));
    return ids.size === 1 ? [...ids][0] : 0;
  }, [group]);

  const credential = useQuery({
    queryKey: ["credential", credentialID],
    queryFn: () => api<Credential>("/admin/credentials/" + credentialID),
    enabled: credentialID > 0,
  });

  const [name, setName] = useState(group?.key ?? "");
  const [url, setUrl] = useState(first?.url ?? "");
  const [modelType, setModelType] = useState(first?.model_type || "openai-completions");
  // url/type 只有被真正编辑过才回写：同组模型可能有不同端点，改名不该把它们压平。
  const [urlDirty, setUrlDirty] = useState(false);
  const [typeDirty, setTypeDirty] = useState(false);
  const [credentialName, setCredentialName] = useState("");
  const [keys, setKeys] = useState<SecretItem[]>([{ key: "api_key", value: "", location: "header" }]);
  const [fetched, setFetched] = useState<string[] | null>(null);
  const [fetchedMeta, setFetchedMeta] = useState<Map<string, DiscoveredModel>>(new Map());
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [pending, setPending] = useState<PendingModel[]>([]);
  const [manualOpen, setManualOpen] = useState(false);
  const [manualId, setManualId] = useState("");
  const [manualName, setManualName] = useState("");
  const [manualCaps, setManualCaps] = useState<CapabilityValues>(EMPTY_CAPABILITIES);
  const [drafts, setDrafts] = useState<Record<number, ExistingModelDraft>>(() => {
    const initial: Record<number, ExistingModelDraft> = {};
    for (const model of group?.models ?? []) initial[model.id] = draftFromModel(model);
    return initial;
  });
  const [openRows, setOpenRows] = useState<Set<number>>(new Set());
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [hydrated, setHydrated] = useState(false);

  // 编辑已有供应商时用服务端返回的掩码值回填，未改动即原样回传（服务端保留原密钥）。
  if (!hydrated && credential.data) {
    setCredentialName(credential.data.name);
    setKeys(
      credential.data.secrets.length > 0
        ? credential.data.secrets.map((s) => ({ key: s.key, value: s.value, location: s.location }))
        : [{ key: "api_key", value: "", location: "header" }],
    );
    setHydrated(true);
  }

  const existingIDs = new Set((group?.models ?? []).map((m) => m.model_id));
  // takenIDs 是「已存在 + 已手动加入」的并集：拉取结果与手动添加共用同一套去重口径。
  const takenIDs = useMemo(
    () => new Set([...(group?.models ?? []).map((m) => m.model_id), ...pending.map((p) => p.modelId)]),
    [group, pending],
  );
  const candidateIDs = (fetched ?? []).filter((id) => !existingIDs.has(id));
  const distinctURLCount = new Set((group?.models ?? []).map((m) => m.url)).size;

  async function fetchModels() {
    setError("");
    setBusy(true);
    try {
      const plain = keys.map((k) => k.value).find((v) => v && !v.includes("*"));
      const res = await api<DiscoverResult>("/admin/provider-models/discover", {
        method: "POST",
        body: JSON.stringify({
          model_type: modelType,
          url,
          api_key: plain ?? "",
          credential_id: plain ? 0 : credentialID,
        }),
      });
      if (!res.ok) {
        setError(res.message ?? t("provider.fetchFailed"));
        return;
      }
      const list = res.models ?? [];
      const candidates = list.filter((id) => !existingIDs.has(id));
      // 上游常一次返回上百个模型；超过上限就默认不勾，让用户显式选择，避免一次点击创建大量模型。
      setFetched(list);
      setFetchedMeta(new Map((res.model_info ?? []).map((info) => [info.id, info])));
      setSelected(new Set(candidates.length > MAX_AUTO_SELECT ? [] : candidates));
      toast(t("provider.fetched", { count: list.length }), "success");
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  function addPending() {
    setError("");
    const id = manualId.trim();
    if (id === "") return setError(t("common.required"));
    if (takenIDs.has(id)) return setError(t("provider.duplicateModel"));
    const contextWindow = parseTokenCount(manualCaps.contextWindow);
    const maxOutputTokens = parseTokenCount(manualCaps.maxOutputTokens);
    if (contextWindow === null || maxOutputTokens === null) return setError(t("model.positiveIntegerRequired"));
    setPending([
      ...pending,
      {
        modelId: id,
        modelName: manualName.trim() || id,
        contextWindow,
        maxOutputTokens,
        supportsImage: manualCaps.supportsImage,
        effortLevels: manualCaps.effortLevels,
      },
    ]);
    setManualId("");
    setManualName("");
    setManualCaps(EMPTY_CAPABILITIES);
  }

  async function submit() {
    if (name.trim() === "" || url.trim() === "") {
      setError(t("common.required"));
      return;
    }
    // 现有模型的能力参数先在本地整体校验：任一行非法就整体不提交，避免半截写库。
    for (const model of group?.models ?? []) {
      const draft = drafts[model.id];
      if (!draft) continue;
      const context = parseTokenCount(draft.capabilities.contextWindow);
      const output = parseTokenCount(draft.capabilities.maxOutputTokens);
      if (context === null || output === null) {
        setError(t("model.positiveIntegerRequired"));
        return;
      }
    }
    // 密钥与凭据名必须成对出现：只填其一时凭据不会被创建，密钥被静默丢弃，
    // 模型落库后没有凭据引用，连通性探测就会 401。
    // 掩码值（含 *）代表「保留已存的密钥」，不算新填的密钥，不要求重填名字。
    const secrets = keys.filter((k) => k.value.trim() !== "");
    const plainSecrets = secrets.filter((k) => !k.value.includes("*"));
    const hasCredentialName = credentialName.trim() !== "";
    if (plainSecrets.length > 0 && !hasCredentialName) {
      setError(t("provider.credentialNameRequired"));
      return;
    }
    // 新建凭据却没有密钥：建出来也是空密钥，直接挡住；编辑既有凭据时留空表示不改动。
    if (hasCredentialName && secrets.length === 0 && credentialID === 0) {
      setError(t("provider.apiKeyRequired"));
      return;
    }
    setBusy(true);
    setError("");
    try {
      let targetCredential = credentialID;
      if (hasCredentialName && secrets.length > 0) {
        if (credentialID > 0) {
          await api("/admin/credentials/" + credentialID, {
            method: "PUT",
            body: JSON.stringify({ name: credentialName, secrets }),
          });
        } else {
          const created = await api<Credential>("/admin/credentials", {
            method: "POST",
            body: JSON.stringify({ name: credentialName, secrets, enabled: true }),
          });
          targetCredential = created.id;
        }
      }

      const patch: Record<string, unknown> = { provider: name };
      if (!group || urlDirty) patch.url = url;
      if (!group || typeDirty) patch.model_type = modelType;
      if (targetCredential > 0) patch.credential_id = targetCredential;

      // 每个模型一次 PUT：共享 patch（供应商/端点/类型/凭据）+ 该行自己的身份与能力字段。
      const failedUpdates = await runBatch(group?.models ?? [], (model) => {
        const draft = drafts[model.id];
        const body: Record<string, unknown> = { ...patch };
        if (draft && !draftEqualsModel(draft, model)) {
          // 已在上面统一校验，这里的 ?? 0 只是兜底。
          body.model_name = draft.modelName;
          body.quota_day = draft.quotaDay;
          body.rpm_limit = draft.rpmLimit;
          body.tpm_limit = draft.tpmLimit;
          body.enabled = draft.enabled;
          body.context_window = parseTokenCount(draft.capabilities.contextWindow) ?? 0;
          body.max_output_tokens = parseTokenCount(draft.capabilities.maxOutputTokens) ?? 0;
          body.supports_image = draft.capabilities.supportsImage;
          body.effort_levels = draft.capabilities.effortLevels;
        }
        return api("/admin/provider-models/" + model.id, { method: "PUT", body: JSON.stringify(body) });
      });

      // 撞车时手动优先：拉取那份被 takenIDs 过滤掉，落库的是带能力参数的手动那份。
      const toCreate: Array<Record<string, unknown>> = [
        ...(fetched ?? [])
          .filter((id) => selected.has(id) && !takenIDs.has(id))
          .map((id) => {
            const meta = fetchedMeta.get(id);
            return {
              provider: name,
              model_id: id,
              model_name: meta?.name || id,
              url,
              model_type: modelType,
              enabled: true,
              context_window: meta?.context_window ?? 0,
              max_output_tokens: meta?.max_output_tokens ?? 0,
              rpm_limit: 0,
              tpm_limit: 0,
              supports_image: meta?.supports_image ?? false,
              effort_levels: meta?.effort_levels ?? [],
            };
          }),
        ...pending.filter((p) => !existingIDs.has(p.modelId)).map((p) => ({
          provider: name,
          model_id: p.modelId,
          model_name: p.modelName,
          url,
          model_type: modelType,
          enabled: true,
          context_window: p.contextWindow,
          max_output_tokens: p.maxOutputTokens,
          rpm_limit: 0,
          tpm_limit: 0,
          supports_image: p.supportsImage,
          effort_levels: p.effortLevels,
        })),
      ].map((body) => (targetCredential > 0 ? { ...body, credential_id: targetCredential } : body));
      const failedCreates = await runBatch(toCreate, (body) =>
        api("/admin/provider-models", { method: "POST", body: JSON.stringify(body) }),
      );

      await client.invalidateQueries({ queryKey: ["provider-models"] });
      await client.invalidateQueries({ queryKey: ["credentials"] });

      const failed = failedUpdates + failedCreates;
      if (failed > 0) {
        setError(t("provider.batchFailed", { failed, total: (group?.models.length ?? 0) + toCreate.length }));
        return;
      }
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  const toggle = (id: string) =>
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });

  const setDraft = (id: number, next: ExistingModelDraft) => setDrafts((prev) => ({ ...prev, [id]: next }));
  const toggleRow = (id: number) =>
    setOpenRows((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });

  return (
    <Drawer
      open
      title={group ? t("provider.edit") : t("provider.new")}
      onClose={onClose}
      footer={
        <>
          <Button variant="secondary" onClick={onClose}>{t("common.cancel")}</Button>
          <Button onClick={() => void submit()} disabled={busy}>{t("common.save")}</Button>
        </>
      }
    >
      <div className="space-y-3">
        <Field label={t("provider.name")}>
          <Input value={name} onChange={(e) => setName(e.target.value)} data-testid="provider-input" />
        </Field>
        <Field label={t("provider.endpoint")}>
          <Input
            value={url}
            onChange={(e) => {
              setUrl(e.target.value);
              setUrlDirty(true);
            }}
            placeholder="https://api.openai.com/v1"
          />
        </Field>
        {group && distinctURLCount > 1 && !urlDirty ? (
          <p className="-mt-1 text-xs text-amber-600">{t("provider.multiEndpoint", { count: distinctURLCount })}</p>
        ) : null}
        <Field label={t("model.type")}>
          <Select
            value={modelType}
            onChange={(e) => {
              setModelType(e.target.value);
              setTypeDirty(true);
            }}
          >
            <option value="openai-completions">openai-completions</option>
            <option value="anthropic-messages">anthropic-messages</option>
            <option value="openai-responses">openai-responses</option>
            <option value="gemini-generate-content">gemini-generate-content</option>
            <option value="openai-decisions">openai-decisions</option>
            <option value="systemone">systemone</option>
          </Select>
        </Field>

        <div className="rounded-lg border border-slate-200 p-3">
          <div className="mb-2 text-sm font-medium text-slate-700">{t("provider.credential")}</div>
          <Field label={t("provider.credentialName")}>
            <Input value={credentialName} onChange={(e) => setCredentialName(e.target.value)} />
          </Field>
          <div className="mt-2 space-y-2">
            <div className="text-xs font-medium text-slate-500">{t("provider.apiKeys")}</div>
            {keys.map((item, index) => (
              <div key={index} className="flex gap-2">
                <Input
                  type="password"
                  value={item.value}
                  onChange={(e) => setKeys(keys.map((k, i) => (i === index ? { ...k, value: e.target.value } : k)))}
                  placeholder="sk-..."
                />
                <Button
                  variant="ghost"
                  className="text-red-600"
                  onClick={() => setKeys(keys.filter((_, i) => i !== index))}
                  disabled={keys.length === 1}
                >
                  ×
                </Button>
              </div>
            ))}
            <Button
              variant="secondary"
              onClick={() => setKeys([...keys, { key: "api_key_" + (keys.length + 1), value: "", location: "header" }])}
            >
              {t("provider.addKey")}
            </Button>
            <p className="text-xs text-slate-500">{t("provider.keepKeyHint")}</p>
          </div>
        </div>

        {group ? (
          <div className="rounded-lg border border-slate-200 p-3">
            <div className="mb-2 text-xs font-medium text-slate-500">
              {t("provider.existingModels", { count: group.models.length })}
            </div>
            <div className="max-h-64 space-y-1 overflow-y-auto">
              {group.models.map((model) => {
                const draft = drafts[model.id] ?? draftFromModel(model);
                const open = openRows.has(model.id);
                const context = parseTokenCount(draft.capabilities.contextWindow);
                const output = parseTokenCount(draft.capabilities.maxOutputTokens);
                return (
                  <div
                    key={model.id}
                    className="rounded-md bg-slate-50 px-2 py-1"
                    data-testid={"existing-model-" + model.model_id}
                  >
                    <div className="flex items-center gap-2">
                      <button
                        type="button"
                        aria-expanded={open}
                        onClick={() => toggleRow(model.id)}
                        className="min-w-0 flex-1 rounded-md text-left focus-visible:outline focus-visible:outline-2 focus-visible:outline-blue-500"
                      >
                        <span className="block truncate font-mono text-xs">{model.model_id}</span>
                        <span className="block truncate text-xs text-slate-500">
                          {draft.modelName} ·{" "}
                          {t("provider.capabilitiesSummary", {
                            context: context !== null && context > 0 ? context : "—",
                            output: output !== null && output > 0 ? output : "—",
                            efforts: draft.capabilities.effortLevels.join(",") || "—",
                          })}
                        </span>
                      </button>
                      <Button variant="ghost" onClick={() => toggleRow(model.id)}>
                        {open ? t("common.collapse") : t("common.expand")}
                      </Button>
                    </div>
                    {open ? (
                      <div className="mt-2 space-y-2 border-t border-slate-200 pt-2">
                        <Field label={t("model.name")}>
                          <Input
                            value={draft.modelName}
                            onChange={(e) => setDraft(model.id, { ...draft, modelName: e.target.value })}
                            data-testid={"existing-name-" + model.model_id}
                          />
                        </Field>
                        <div className="flex items-end gap-3">
                          <div className="flex-1">
                            <Field label={t("model.quotaDay")}>
                              <Input
                                type="number"
                                min={0}
                                value={draft.quotaDay}
                                onChange={(e) => setDraft(model.id, { ...draft, quotaDay: Number(e.target.value) })}
                                data-testid={"existing-quota-" + model.model_id}
                              />
                            </Field>
                          </div>
                          <label className="mb-2 flex items-center gap-2 text-sm">
                            <input
                              type="checkbox"
                              checked={draft.enabled}
                              onChange={(e) => setDraft(model.id, { ...draft, enabled: e.target.checked })}
                              data-testid={"existing-enabled-" + model.model_id}
                            />
                            {t("common.enabled")}
                          </label>
                        </div>
                        <div className="flex items-end gap-3">
                          <div className="flex-1">
                            <Field label={t("model.rpm")} hint={t("model.rpmHint")}>
                              <Input
                                type="number"
                                min={0}
                                value={draft.rpmLimit}
                                onChange={(e) => setDraft(model.id, { ...draft, rpmLimit: Number(e.target.value) })}
                                data-testid={"existing-" + model.model_id + "-rpm"}
                              />
                            </Field>
                          </div>
                          <div className="flex-1">
                            <Field label={t("model.tpm")}>
                              <Input
                                type="number"
                                min={0}
                                value={draft.tpmLimit}
                                onChange={(e) => setDraft(model.id, { ...draft, tpmLimit: Number(e.target.value) })}
                                data-testid={"existing-" + model.model_id + "-tpm"}
                              />
                            </Field>
                          </div>
                        </div>
                        <CapabilityFields
                          value={draft.capabilities}
                          onChange={(next) => setDraft(model.id, { ...draft, capabilities: next })}
                          testIdPrefix={"existing-" + model.model_id}
                        />
                      </div>
                    ) : null}
                  </div>
                );
              })}
            </div>
          </div>
        ) : null}

        <div className="flex items-center gap-2">
          <Button variant="secondary" onClick={() => void fetchModels()} disabled={busy || url.trim() === ""}>
            {t("provider.fetch")}
          </Button>
          <Button variant="secondary" onClick={() => setManualOpen((open) => !open)} disabled={busy}>
            {t("provider.addModel")}
          </Button>
          {fetched ? <span className="text-xs text-slate-500">{t("provider.fetched", { count: fetched.length })}</span> : null}
        </div>

        {manualOpen ? (
          <div className="space-y-2 rounded-lg border border-slate-200 p-3">
            <Field label={t("model.modelId")}>
              <Input
                value={manualId}
                onChange={(e) => setManualId(e.target.value)}
                placeholder="gpt-4o"
                data-testid="manual-model-id"
              />
            </Field>
            <Field label={t("model.name")} hint={t("provider.nameHint")}>
              <Input value={manualName} onChange={(e) => setManualName(e.target.value)} data-testid="manual-model-name" />
            </Field>
            <p className="text-xs text-slate-500">{t("provider.tokenHint")}</p>
            <CapabilityFields value={manualCaps} onChange={setManualCaps} />
            <div className="flex justify-end">
              <Button onClick={addPending}>{t("provider.addToPending")}</Button>
            </div>
          </div>
        ) : null}

        {pending.length > 0 ? (
          <div className="rounded-lg border border-slate-200 p-3">
            <div className="mb-2 text-xs font-medium text-slate-500">{t("provider.pendingModels")}</div>
            <div className="space-y-1">
              {pending.map((item) => (
                <div
                  key={item.modelId}
                  className="flex items-center gap-2 rounded-md bg-slate-50 px-2 py-1"
                  data-testid={"pending-" + item.modelId}
                >
                  <div className="min-w-0 flex-1">
                    <div className="truncate font-mono text-xs">{item.modelId}</div>
                    <div className="truncate text-xs text-slate-500">
                      {item.modelName} ·{" "}
                      {t("provider.capabilitiesSummary", {
                        context: item.contextWindow > 0 ? item.contextWindow : "—",
                        output: item.maxOutputTokens > 0 ? item.maxOutputTokens : "—",
                        efforts: item.effortLevels.join(",") || "—",
                      })}
                    </div>
                  </div>
                  <Button
                    variant="ghost"
                    className="text-red-600"
                    onClick={() => setPending(pending.filter((p) => p.modelId !== item.modelId))}
                  >
                    {t("common.delete")}
                  </Button>
                </div>
              ))}
            </div>
          </div>
        ) : null}

        {fetched ? (
          <div className="rounded-lg border border-slate-200 p-3">
            <div className="mb-2 text-xs font-medium text-slate-500">{t("provider.modelsToAdd")}</div>
            {candidateIDs.length > MAX_AUTO_SELECT ? (
              <p className="mb-2 text-xs text-amber-600">{t("provider.tooManyHint", { count: candidateIDs.length })}</p>
            ) : null}
            <div className="max-h-56 space-y-1 overflow-y-auto">
              {fetched.map((id) => {
                const exists = takenIDs.has(id);
                const meta = fetchedMeta.get(id);
                // 上游只给了 id 时没有可展示的能力，不渲染占位摘要（避免每行都是「— · — · —」）。
                const hasCapabilities =
                  meta !== undefined &&
                  Boolean(meta.name || meta.context_window || meta.max_output_tokens || meta.supports_image || meta.effort_levels?.length);
                return (
                  <label key={id} className="flex items-center gap-2 text-sm">
                    <input
                      type="checkbox"
                      aria-label={id}
                      checked={exists || selected.has(id)}
                      disabled={exists}
                      onChange={() => toggle(id)}
                    />
                    <span className="font-mono text-xs">{id}</span>
                    {meta && hasCapabilities ? (
                      <span className="truncate text-xs text-slate-500" data-testid={"fetch-meta-" + id}>
                        {meta.name ? meta.name + " · " : ""}
                        {t("provider.capabilitiesSummary", {
                          context: meta.context_window ?? "—",
                          output: meta.max_output_tokens ?? "—",
                          efforts: meta.effort_levels?.join(",") || "—",
                        })}
                        {meta.supports_image ? " · " + t("provider.imageSupported") : ""}
                      </span>
                    ) : null}
                    {exists ? <span className="text-xs text-slate-400">{t("provider.existing")}</span> : null}
                  </label>
                );
              })}
              {fetched.length === 0 ? <p className="text-xs text-slate-500">{t("common.empty")}</p> : null}
            </div>
          </div>
        ) : null}

        {error ? <ErrorText>{error}</ErrorText> : null}
      </div>
    </Drawer>
  );
}

// EFFORT_OPTIONS 是 reasoning_effort 的可选等级（升序）；与后端 model.effortLevelLadder 同口径。
const EFFORT_OPTIONS = ["none", "minimal", "low", "medium", "high", "xhigh", "max"];

// CapabilityValues 是能力字段的草稿表示：两个上限用字符串承接（可填 128K / 1M，且能区分「空」与 0）。
type CapabilityValues = {
  contextWindow: string;
  maxOutputTokens: string;
  supportsImage: boolean;
  effortLevels: string[];
};

export const EMPTY_CAPABILITIES: CapabilityValues = {
  contextWindow: "",
  maxOutputTokens: "",
  supportsImage: false,
  effortLevels: [],
};

/** CapabilityFields 是模型能力字段块：编辑抽屉与手动添加表单共用，避免两处能力口径漂移。 */
function CapabilityFields({
  value,
  onChange,
  testIdPrefix = "model",
}: {
  value: CapabilityValues;
  onChange: (next: CapabilityValues) => void;
  testIdPrefix?: string;
}) {
  const { t } = useI18n();
  return (
    <div className="space-y-2 rounded-lg border border-slate-200 p-3">
      <div className="text-sm font-medium text-slate-700">{t("model.capabilities")}</div>
      <p className="text-xs text-slate-500">{t("model.capabilitiesHint")}</p>
      <Field label={t("model.contextWindow")} hint={t("model.contextWindowHint")}>
        <Input
          inputMode="numeric"
          value={value.contextWindow}
          onChange={(e) => onChange({ ...value, contextWindow: e.target.value })}
          placeholder="128000 或 128K"
          data-testid={testIdPrefix + "-context-window"}
        />
      </Field>
      <Field label={t("model.maxOutputTokens")} hint={t("model.maxOutputTokensHint")}>
        <Input
          inputMode="numeric"
          value={value.maxOutputTokens}
          onChange={(e) => onChange({ ...value, maxOutputTokens: e.target.value })}
          placeholder="8192 或 8K"
          data-testid={testIdPrefix + "-max-output-tokens"}
        />
      </Field>
      <label className="flex items-center gap-2 text-sm">
        <input
          type="checkbox"
          checked={value.supportsImage}
          onChange={(e) => onChange({ ...value, supportsImage: e.target.checked })}
          data-testid={testIdPrefix + "-supports-image"}
        />
        {t("model.supportsImage")}
      </label>
      <p className="text-xs text-slate-500">{t("model.supportsImageHint")}</p>
      <div className="text-sm">{t("model.effortLevels")}</div>
      <div className="flex flex-wrap gap-3 text-sm" data-testid={testIdPrefix + "-effort-levels"}>
        {EFFORT_OPTIONS.map((level) => (
          <label key={level} className="flex items-center gap-1">
            <input
              type="checkbox"
              checked={value.effortLevels.includes(level)}
              onChange={(e) =>
                onChange({
                  ...value,
                  effortLevels: e.target.checked
                    ? [...value.effortLevels, level]
                    : value.effortLevels.filter((item) => item !== level),
                })
              }
            />
            {level}
          </label>
        ))}
      </div>
      <p className="text-xs text-slate-500">{t("model.effortLevelsHint")}</p>
    </div>
  );
}

/**
 * ModelDrawer 只编辑模型自身的能力与身份：显示名、配额、限流、启停，以及上下文窗口、
 * 输出上限、图片支持、effort 等级。计价相关的配置（币种、峰谷开关、采信上游成本）
 * 属于价目，统一在价目抽屉里改。
 */
function ModelDrawer({ model, onClose }: { model: ProviderModel; onClose: () => void }) {
  const { t } = useI18n();
  const client = useQueryClient();
  const [modelName, setModelName] = useState(model.model_name);
  const [quotaDay, setQuotaDay] = useState(model.quota_day);
  const [rpmLimit, setRpmLimit] = useState(model.rpm_limit);
  const [tpmLimit, setTpmLimit] = useState(model.tpm_limit);
  const [enabled, setEnabled] = useState(model.enabled);
  // 空输入用空串承接（不能塞进 number，否则用户删空就变成 0 而无法区分「未配置」）。
  const [capabilities, setCapabilities] = useState<CapabilityValues>({
    contextWindow: model.context_window > 0 ? String(model.context_window) : "",
    maxOutputTokens: model.max_output_tokens > 0 ? String(model.max_output_tokens) : "",
    supportsImage: model.supports_image,
    effortLevels: model.effort_levels,
  });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function submit() {
    setError("");
    const context = parseTokenCount(capabilities.contextWindow);
    const output = parseTokenCount(capabilities.maxOutputTokens);
    if (context === null || output === null) {
      setError(t("model.positiveIntegerRequired"));
      return;
    }
    setBusy(true);
    try {
      await api("/admin/provider-models/" + model.id, {
        method: "PUT",
        body: JSON.stringify({
          model_name: modelName,
          quota_day: quotaDay,
          rpm_limit: rpmLimit,
          tpm_limit: tpmLimit,
          enabled,
          context_window: context,
          max_output_tokens: output,
          supports_image: capabilities.supportsImage,
          effort_levels: capabilities.effortLevels,
        }),
      });
      await client.invalidateQueries({ queryKey: ["provider-models"] });
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Drawer
      open
      title={t("model.edit")}
      onClose={onClose}
      footer={
        <>
          <Button variant="secondary" onClick={onClose}>{t("common.cancel")}</Button>
          <Button onClick={() => void submit()} disabled={busy}>{t("common.save")}</Button>
        </>
      }
    >
      <div className="space-y-3">
        <Field label={t("model.modelId")}><Input value={model.model_id} disabled /></Field>
        <Field label={t("model.name")}><Input value={modelName} onChange={(e) => setModelName(e.target.value)} /></Field>
        <Field label={t("model.quotaDay")}>
          <Input type="number" min={0} value={quotaDay} onChange={(e) => setQuotaDay(Number(e.target.value))} />
        </Field>
        <div className="flex items-end gap-3">
          <div className="flex-1">
            <Field label={t("model.rpm")} hint={t("model.rpmHint")}>
              <Input type="number" min={0} value={rpmLimit} onChange={(e) => setRpmLimit(Number(e.target.value))} />
            </Field>
          </div>
          <div className="flex-1">
            <Field label={t("model.tpm")}>
              <Input type="number" min={0} value={tpmLimit} onChange={(e) => setTpmLimit(Number(e.target.value))} />
            </Field>
          </div>
        </div>
        <label className="flex items-center gap-2 text-sm">
          <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
          {t("common.enabled")}
        </label>

        <CapabilityFields value={capabilities} onChange={setCapabilities} />

        {error ? <ErrorText>{error}</ErrorText> : null}
      </div>
    </Drawer>
  );
}
