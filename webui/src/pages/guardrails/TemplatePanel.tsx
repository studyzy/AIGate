import { useState } from "react";

import {
  guardrailApi,
  guardrailKeys,
  instantiateTemplate,
  useBindings,
  useGuardrails,
  useModels,
  useTemplates,
  type Guardrail,
  type GuardrailInstantiateInput,
  type GuardrailInstantiateResult,
  type GuardrailTemplate,
} from "@/api/guardrails";
import { QueryError } from "@/components/ui/QueryError";
import { Badge, Button, EmptyState, ErrorText, Field, Input, Select, Spinner } from "@/components/ui/primitives";
import { useApiMutation } from "@/hooks/useApiMutation";
import { useI18n } from "@/i18n";

import { TemplateResultList } from "./GuardrailList";

/** 待启用清单的一行：逐条 review 后启用并绑定，复用现有 toggle / replaceBindings。 */
function PendingRow({ name, guardrail }: { name: string; guardrail: Guardrail | null }) {
  const { t } = useI18n();
  const bindings = useBindings(guardrail?.id ?? null);
  const toggle = useApiMutation(
    [guardrailKeys.all],
    (id: number) => guardrailApi.toggle(id, true),
    { successKey: "common.saved" },
  );
  const bind = useApiMutation(
    [guardrailKeys.all, guardrailKeys.bindings(guardrail?.id ?? 0)],
    (id: number) => guardrailApi.replaceBindings(id, [{ scope: "site", target_id: 0, enabled: true }]),
    { successKey: "common.saved" },
  );

  async function review() {
    if (!guardrail) return;
    await toggle.mutateAsync(guardrail.id);
    await bind.mutateAsync(guardrail.id);
  }

  return (
    <li className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-slate-200 px-3 py-2" data-testid={"pending-" + name}>
      <div className="text-sm">
        <span className="font-medium">{name}</span>
        {guardrail ? (
          <span className="ml-2 text-xs text-slate-500">
            {guardrail.kind} · {t("guardrail.bindings")}: {String(bindings.data?.bindings?.length ?? guardrail.bindings?.length ?? 0)}
          </span>
        ) : null}
      </div>
      <div className="flex items-center gap-2">
        {guardrail?.enabled ? <Badge tone="green">{t("common.enabled")}</Badge> : <Badge>{t("common.disabled")}</Badge>}
        <Button
          variant="secondary"
          disabled={!guardrail || toggle.isPending || bind.isPending}
          onClick={() => void review()}
        >
          {t("guardrail.template.enableBind")}
        </Button>
      </div>
    </li>
  );
}

/** 模板列表 → 参数填写 → 批量实例化 → created/skipped 结果 → 待启用清单（设计 §7.3、§805）。 */
export function TemplatePanel() {
  const { t } = useI18n();
  const templates = useTemplates();
  const models = useModels();
  const guardrails = useGuardrails();
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [params, setParams] = useState<Record<string, string>>({});
  const [modelId, setModelId] = useState("");
  const [namePrefix, setNamePrefix] = useState("");
  const [result, setResult] = useState<GuardrailInstantiateResult | null>(null);

  const instantiate = useApiMutation(
    [guardrailKeys.all, guardrailKeys.templates],
    (vars: { id: string; input: GuardrailInstantiateInput }) => instantiateTemplate(vars.id, vars.input),
    { successKey: "common.saved", onSuccess: (data) => setResult(data) },
  );

  const selected: GuardrailTemplate | null = templates.data?.items.find((it) => it.id === selectedId) ?? null;
  const parameters = selected?.parameters ?? [];
  const missingParameter = parameters.some((p) => p.required && !params[p.name]?.trim());
  const needsModel = Boolean(selected?.requires_parameters);
  const canInstantiate = Boolean(selected) && !missingParameter && (!needsModel || modelId !== "");

  function select(template: GuardrailTemplate) {
    setSelectedId(template.id);
    setParams({});
    setModelId("");
    setResult(null);
  }

  function submit() {
    if (!selected || !canInstantiate) return;
    const input: GuardrailInstantiateInput = {};
    if (parameters.length > 0) input.parameters = params;
    if (modelId !== "") input.model_id = Number(modelId);
    if (namePrefix.trim() !== "") input.name_prefix = namePrefix.trim();
    instantiate.mutate({ id: selected.id, input });
  }

  const pending = (result?.created ?? []).map((name) => ({
    name,
    guardrail: guardrails.data?.items.find((g) => g.name === name) ?? null,
  }));

  return (
    <div className="space-y-4">
      <div>
        <h2 className="text-base font-semibold">{t("guardrail.template.title")}</h2>
        <p className="mt-1 text-xs text-slate-500">{t("guardrail.template.note")}</p>
        <p className="mt-1 text-xs text-slate-500">{t("guardrail.template.upstreamHint")}</p>
      </div>

      {templates.isError ? (
        <QueryError error={templates.error} onRetry={() => void templates.refetch()} />
      ) : templates.isLoading ? (
        <Spinner label={t("common.loading")} />
      ) : (templates.data?.items ?? []).length === 0 ? (
        <EmptyState title={t("guardrail.template.emptyTitle")} />
      ) : (
        <ul className="space-y-2" data-testid="template-list">
          {(templates.data?.items ?? []).map((item) => (
            <li
              key={item.id}
              className="flex flex-wrap items-start justify-between gap-2 rounded-md border border-slate-200 px-3 py-2"
              data-testid={"template-" + item.id}
            >
              <div className="max-w-2xl text-sm">
                <div className="font-medium">{item.title}</div>
                <div className="text-xs text-slate-500">{item.id}</div>
                <p className="mt-1 text-xs text-slate-600">{item.description}</p>
                <div className="mt-1 flex flex-wrap gap-1">
                  <Badge>{t("guardrail.template.complexity")}: {item.complexity}</Badge>
                  <Badge>{t("guardrail.template.definitions")}: {String(item.definition_count)}</Badge>
                  {(item.tags ?? []).map((tag) => <Badge key={tag}>{tag}</Badge>)}
                  {item.requires_parameters ? <Badge tone="amber">{t("guardrail.template.needsParams")}</Badge> : null}
                  <Badge tone={item.available ? "green" : "red"}>
                    {item.available ? t("guardrail.template.available") : t("guardrail.template.unavailable")}
                  </Badge>
                </div>
              </div>
              <Button variant={selectedId === item.id ? "primary" : "secondary"} onClick={() => select(item)}>
                {t("guardrail.template.select")}
              </Button>
            </li>
          ))}
        </ul>
      )}

      {selected ? (
        <div className="space-y-3 rounded-md border border-slate-200 p-3" data-testid="template-form">
          <div className="text-sm font-medium">{selected.title}</div>
          {parameters.length > 0 ? (
            <div className="grid gap-3 sm:grid-cols-2" data-testid="template-parameters">
              {parameters.map((p) => (
                <Field key={p.name} label={p.label || p.name} hint={p.placeholder}>
                  <Input
                    aria-label={p.label || p.name}
                    value={params[p.name] ?? ""}
                    onChange={(e) => setParams({ ...params, [p.name]: e.target.value })}
                  />
                </Field>
              ))}
              <Field label={t("guardrail.template.model")}>
                <Select aria-label={t("guardrail.template.model")} value={modelId} onChange={(e) => setModelId(e.target.value)}>
                  <option value="">{t("guardrail.template.modelPlaceholder")}</option>
                  {(models.data?.models ?? []).map((m) => (
                    <option key={m.id} value={String(m.id)}>{m.model_name || m.model_id}</option>
                  ))}
                </Select>
              </Field>
            </div>
          ) : null}
          <Field label={t("guardrail.template.namePrefix")}>
            <Input
              aria-label={t("guardrail.template.namePrefix")}
              value={namePrefix}
              onChange={(e) => setNamePrefix(e.target.value)}
            />
          </Field>
          <div className="flex items-center gap-2">
            <Button disabled={!canInstantiate || instantiate.isPending} onClick={submit}>
              {t("guardrail.template.instantiate")}
            </Button>
            {instantiate.isError ? <ErrorText>{instantiate.error.message}</ErrorText> : null}
          </div>
        </div>
      ) : null}

      {result ? (
        <div className="space-y-3" data-testid="template-results">
          <h3 className="text-sm font-semibold">{t("guardrail.template.results")}</h3>
          <TemplateResultList results={[
            ...result.created.map((name) => ({ name, status: "created" as const })),
            ...result.skipped.map((item) => ({ name: item.name, status: "skipped" as const, reason: item.reason })),
          ]} />
          <p className="text-xs text-slate-500">{result.note}</p>
        </div>
      ) : null}

      <div className="space-y-2" data-testid="template-pending">
        <h3 className="text-sm font-semibold">{t("guardrail.template.pending")}</h3>
        {pending.length === 0 ? (
          <p className="text-xs text-slate-500">{t("guardrail.template.pendingEmpty")}</p>
        ) : (
          <ul className="space-y-2">
            {pending.map((item) => <PendingRow key={item.name} name={item.name} guardrail={item.guardrail} />)}
          </ul>
        )}
      </div>
    </div>
  );
}
