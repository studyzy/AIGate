import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useMemo, useState } from "react";

import type { Credential } from "@/api/types";
import { Drawer } from "@/components/ui/Overlay";
import { useToast } from "@/components/ui/Toast";
import { Button, ErrorText, Field, Input, Select } from "@/components/ui/primitives";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";
import { parseTokenCount } from "@/lib/tokens";
import { CredentialFormDialog } from "@/pages/credentials/CredentialFormDialog";

import { runBatch } from "./batch";
import { CapabilityFields, EMPTY_CAPABILITIES, type CapabilityValues } from "./capabilities";
import { groupProviderModels, uniqueCredentialIds, type ProviderGroup } from "./groups";

// PendingModel 是手动添加、尚未保存的模型：能力参数在加入列表时就已解析成整数。
type PendingModel = {
  modelId: string;
  modelName: string;
  contextWindow: number;
  maxOutputTokens: number;
  supportsImage: boolean;
  effortLevels: string[];
};

// MAX_AUTO_SELECT 是「拉取模型」后默认勾选的上限：超过就一个都不勾，避免一次点出上百个请求。
const MAX_AUTO_SELECT = 20;

// DiscoveredModel 是上游模型列表解析后的能力真值形状，字段名与 POST /admin/provider-models 一致。
// mode 是上游声明的模型类型：chat / embedding / decisions。
type DiscoveredModel = {
  id: string;
  name?: string;
  context_window?: number;
  max_output_tokens?: number;
  supports_image?: boolean;
  effort_levels?: string[];
  mode?: string;
};

// MODEL_TYPE_OF_MODE：导入时按上游 mode 选协议（嵌入 → openai-embeddings，
// 决策 → openai-decisions）；chat 或缺失时沿用表单选择的 model_type。
function modelTypeForMode(mode: string | undefined, fallback: string): string {
  if (mode === "embedding") return "openai-embeddings";
  if (mode === "decisions") return "openai-decisions";
  return fallback;
}

// modeLabelKey 把上游 mode 映射到 i18n 键；未知/缺失返回 null（不展示 mode 标签）。
function modeLabelKey(mode: string | undefined): "provider.mode.chat" | "provider.mode.embedding" | "provider.mode.decisions" | null {
  if (mode === "chat") return "provider.mode.chat";
  if (mode === "embedding") return "provider.mode.embedding";
  if (mode === "decisions") return "provider.mode.decisions";
  return null;
}
type DiscoverResult = {
  ok: boolean;
  models?: string[];
  model_info?: DiscoveredModel[];
  error_kind?: string;
  message?: string;
};

// createModelGroup 创建模型组：后端拒绝同一组混用无凭据 0 与真实凭据，
// 混合选择时先按正数凭据建组，再给新建模型组补一条 credential_id=0 的变体。
async function createModelGroup(fields: Record<string, unknown>, credentialIDs: number[]): Promise<void> {
  const positiveIDs = credentialIDs.filter((id) => id > 0);
  const mixed = credentialIDs.includes(0) && positiveIDs.length > 0;
  const res = await api<{ models?: Array<{ id: number }> }>("/admin/provider-model-groups", {
    method: "POST",
    body: JSON.stringify({
      ...fields,
      credential_ids: mixed ? positiveIDs : credentialIDs,
    }),
  });
  if (!mixed) return;
  const repID = res.models?.[0]?.id;
  if (repID === undefined) throw new Error("created model group returned no models");
  try {
    await api("/admin/provider-model-groups/" + repID + "/variants", {
      method: "POST",
      body: JSON.stringify({ credential_id: 0 }),
    });
  } catch (err) {
    // 第二步失败时清掉刚建出的组，避免重试再次撞 409；清理失败不覆盖原始错误。
    try {
      await api("/admin/provider-model-groups/" + repID, { method: "DELETE" });
    } catch {
      // 忽略补偿删除错误。
    }
    throw err;
  }
}

export function ProviderDrawer({ group, onClose }: { group: ProviderGroup | null; onClose: () => void }) {
  const { t } = useI18n();
  const toast = useToast();
  const client = useQueryClient();
  const isEdit = group !== null;

  const first = group?.models[0];
  // 打开时的凭据集合快照：后续 refetch 不能改写它，凭据 diff 以这份快照为准。
  const [initialCredIDs] = useState(() => uniqueCredentialIds(group?.models ?? []));
  const [selectedCreds, setSelectedCreds] = useState<Set<number>>(() => new Set(initialCredIDs));

  const credentials = useQuery({
    queryKey: ["credentials"],
    queryFn: () => api<{ credentials: Credential[] }>("/admin/credentials"),
  });
  const credList = credentials.data?.credentials ?? [];

  const [name, setName] = useState(group?.key ?? "");
  const [url, setUrl] = useState(first?.url ?? "");
  const [modelType, setModelType] = useState(first?.protocol_type || "openai-completions");
  // url/type 只有被真正编辑过才回写：同组模型可能有不同端点，改名不该把它们压平。
  const [urlDirty, setUrlDirty] = useState(false);
  const [typeDirty, setTypeDirty] = useState(false);
  const [credDialogOpen, setCredDialogOpen] = useState(false);
  const [fetched, setFetched] = useState<string[] | null>(null);
  const [fetchedMeta, setFetchedMeta] = useState<Map<string, DiscoveredModel>>(new Map());
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [pending, setPending] = useState<PendingModel[]>([]);
  const [manualOpen, setManualOpen] = useState(false);
  const [manualId, setManualId] = useState("");
  const [manualName, setManualName] = useState("");
  const [manualCaps, setManualCaps] = useState<CapabilityValues>(EMPTY_CAPABILITIES);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const modelGroups = useMemo(() => (group ? groupProviderModels(group) : []), [group]);
  const existingIDs = new Set((group?.models ?? []).map((m) => m.model_id));
  // takenIDs 是「已存在 + 已手动加入」的并集：拉取结果与手动添加共用同一套去重口径。
  const takenIDs = useMemo(
    () => new Set([...(group?.models ?? []).map((m) => m.model_id), ...pending.map((p) => p.modelId)]),
    [group, pending],
  );
  const candidateIDs = (fetched ?? []).filter((id) => !existingIDs.has(id));
  const distinctURLCount = new Set((group?.models ?? []).map((m) => m.url)).size;

  function toggleCred(id: number) {
    setSelectedCreds((prev) => {
      const next = new Set(prev);
      if (!isEdit) {
        if (id === 0) {
          // 新建供应商时「无凭据」与具体凭据互斥。
          next.clear();
          if (!prev.has(0)) next.add(0);
          return next;
        }
        next.delete(0);
        if (next.has(id)) next.delete(id);
        else next.add(id);
        return next;
      }
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  }

  function credentialForRequest(): number | null {
    let positive: number | null = null;
    for (const id of selectedCreds) {
      if (id > 0) {
        positive = id;
        break;
      }
    }
    if (positive !== null) return positive;
    return selectedCreds.has(0) ? 0 : null;
  }

  async function fetchModels() {
    setError("");
    const credID = credentialForRequest();
    if (credID === null) {
      setError(t("provider.selectCredentialRequired"));
      return;
    }
    setBusy(true);
    try {
      const res = await api<DiscoverResult>("/admin/provider-models/discover", {
        method: "POST",
        body: JSON.stringify({
          model_type: modelType,
          url,
          credential_id: credID,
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
    const credIDs = [...selectedCreds];
    if (credIDs.length === 0) {
      setError(t("provider.selectCredentialRequired"));
      return;
    }
    if (!isEdit && selectedCreds.has(0) && credIDs.some((id) => id > 0)) {
      setError(t("provider.selectCredentialRequired"));
      return;
    }
    setBusy(true);
    setError("");
    try {
      // 撞车时手动优先：拉取那份被 takenIDs 过滤掉，落库的是带能力参数的手动那份。
      const newModels: Array<Record<string, unknown>> = [
        ...(fetched ?? [])
          .filter((id) => selected.has(id) && !takenIDs.has(id))
          .map((id) => {
            const meta = fetchedMeta.get(id);
            return {
              provider: name.trim(),
              model_id: id,
              model_name: meta?.name || id,
              url,
              model_type: modelTypeForMode(meta?.mode, modelType),
              enabled: true,
              rpm_limit: 0,
              tpm_limit: 0,
              context_window: meta?.context_window ?? 0,
              max_output_tokens: meta?.max_output_tokens ?? 0,
              supports_image: meta?.supports_image ?? false,
              effort_levels: meta?.effort_levels ?? [],
            };
          }),
        ...pending
          .filter((p) => !existingIDs.has(p.modelId))
          .map((p) => ({
            provider: name.trim(),
            model_id: p.modelId,
            model_name: p.modelName,
            url,
            model_type: modelType,
            enabled: true,
            rpm_limit: 0,
            tpm_limit: 0,
            context_window: p.contextWindow,
            max_output_tokens: p.maxOutputTokens,
            supports_image: p.supportsImage,
            effort_levels: p.effortLevels,
          })),
      ];

      const ops: Array<() => Promise<unknown>> = [];
      if (isEdit) {
        if (name !== group.key) {
          for (const model of group.models) {
            ops.push(() =>
              api("/admin/provider-models/" + model.id, {
                method: "PUT",
                body: JSON.stringify({ provider: name.trim() }),
              }),
            );
          }
        }
        if (urlDirty) {
          for (const model of group.models) {
            ops.push(() =>
              api("/admin/provider-models/" + model.id, {
                method: "PUT",
                body: JSON.stringify({ url }),
              }),
            );
          }
        }
        if (typeDirty) {
          for (const mg of modelGroups) {
            ops.push(() =>
              api("/admin/provider-model-groups/" + mg.rep.id, {
                method: "PUT",
                body: JSON.stringify({ model_type: modelType }),
              }),
            );
          }
        }
        const added = credIDs.filter((id) => !initialCredIDs.includes(id));
        const removed = initialCredIDs.filter((id) => !selectedCreds.has(id));
        for (const credID of added) {
          for (const mg of modelGroups) {
            ops.push(() =>
              api("/admin/provider-model-groups/" + mg.rep.id + "/variants", {
                method: "POST",
                body: JSON.stringify({ credential_id: credID }),
              }),
            );
          }
        }
        for (const model of group.models) {
          if (removed.includes(model.credential_id)) {
            ops.push(() => api("/admin/provider-models/" + model.id, { method: "DELETE" }));
          }
        }
      }

      const opsResult = await runBatch(ops, (op) => op());
      const createsResult = await runBatch(newModels, (fields) => createModelGroup(fields, credIDs));

      await client.invalidateQueries({ queryKey: ["provider-models"] });
      await client.invalidateQueries({ queryKey: ["credentials"] });
      // 上游模型变动手工建的下游候选边（候选上游清单）会变，模型服务页缓存一并失效。
      await client.invalidateQueries({ queryKey: ["service-models"] });

      const failed = opsResult.failed + createsResult.failed;
      const total = ops.length + newModels.length;
      if (failed > 0) {
        const firstError = opsResult.firstError ?? createsResult.firstError;
        const message =
          t("provider.batchFailed", { failed, total }) + (firstError ? `: ${firstError}` : "");
        toast(message);
        onClose();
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

  return (
    <>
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
              {/* 存量 systemone 模型保留当前值可选/展示，但新建时不再暴露第二种决策协议。 */}
              {modelType === "systemone" ? <option value="systemone">systemone</option> : null}
              <option value="openai-embeddings">openai-embeddings</option>
            </Select>
          </Field>

          <div className="rounded-lg border border-line p-3">
            <div className="mb-2 flex items-center justify-between">
              <div className="text-sm font-medium text-slate-700">{t("provider.credentialList")}</div>
              <Button variant="secondary" onClick={() => setCredDialogOpen(true)}>
                {t("credential.new")}
              </Button>
            </div>
            <div className="space-y-2">
              {credList.map((c) => (
                <label key={c.id} className="flex items-center gap-2 text-sm">
                  <input
                    type="checkbox"
                    checked={selectedCreds.has(c.id)}
                    onChange={() => toggleCred(c.id)}
                    data-testid={"provider-credential-" + c.id}
                  />
                  <span>{c.name}</span>
                </label>
              ))}
              <label className="flex items-center gap-2 text-sm">
                <input
                  type="checkbox"
                  checked={selectedCreds.has(0)}
                  onChange={() => toggleCred(0)}
                  data-testid="provider-credential-none"
                />
                <span>{t("provider.noCredential")}</span>
              </label>
            </div>
            {selectedCreds.size === 0 ? (
              <p className="mt-2 text-xs text-amber-600">{t("provider.selectCredentialRequired")}</p>
            ) : null}
          </div>

          {group ? (
            <div className="rounded-lg border border-line p-3">
              <div className="mb-2 text-xs font-medium text-slate-500">
                {t("provider.existingModels", { count: modelGroups.length })}
              </div>
              <div className="space-y-1">
                {modelGroups.map((mg) => (
                  <div
                    key={mg.key}
                    className="flex items-center gap-2 rounded-md bg-surface-muted px-2 py-1"
                    data-testid={"existing-model-" + mg.modelId}
                  >
                    <span className="min-w-0 flex-1 truncate font-mono text-xs">{mg.modelId}</span>
                    <span className="text-xs text-slate-500">
                      {t("provider.variantCount", { count: mg.rows.length })}
                    </span>
                  </div>
                ))}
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
            <div className="space-y-2 rounded-lg border border-line p-3">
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
            <div className="rounded-lg border border-line p-3">
              <div className="mb-2 text-xs font-medium text-slate-500">{t("provider.pendingModels")}</div>
              <div className="space-y-1">
                {pending.map((item) => (
                  <div
                    key={item.modelId}
                    className="flex items-center gap-2 rounded-md bg-surface-muted px-2 py-1"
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
            <div className="rounded-lg border border-line p-3">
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
                    Boolean(meta.name || meta.context_window || meta.max_output_tokens || meta.supports_image || meta.effort_levels?.length || modeLabelKey(meta.mode));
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
                          {modeLabelKey(meta.mode) ? " · " + t(modeLabelKey(meta.mode)!) : ""}
                        </span>
                      ) : null}
                      {exists ? <span className="text-xs text-slate-500">{t("provider.existing")}</span> : null}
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
      {credDialogOpen ? (
        <CredentialFormDialog
          credential={null}
          onClose={() => setCredDialogOpen(false)}
          onSaved={(created) =>
            setSelectedCreds((prev) => {
              const next = new Set(prev);
              if (!isEdit) next.delete(0);
              next.add(created.id);
              return next;
            })
          }
        />
      ) : null}
    </>
  );
}
