import { useState } from "react";

import {
  guardrailApi,
  guardrailKeys,
  useKinds,
  usePresets,
  type Guardrail,
  type GuardrailBindingInput,
  type GuardrailConfig,
  type GuardrailInput,
  type GuardrailPreset,
  type KindCapability,
} from "@/api/guardrails";
import { Drawer } from "@/components/ui/Overlay";
import { Button, Field, Input, Select } from "@/components/ui/primitives";
import { useApiMutation } from "@/hooks/useApiMutation";
import { useI18n } from "@/i18n";
import type { MessageKey } from "@/i18n/en";

import { BindingsEditor, validateBindings } from "./BindingsEditor";
import { DecisionConfig } from "./kinds/DecisionConfig";
import { HTTPConfig } from "./kinds/HTTPConfig";
import { JudgeConfig } from "./kinds/JudgeConfig";
import { KeywordConfig } from "./kinds/KeywordConfig";

export const EVENT_HOOKS = ["pre_call", "post_call", "logging_only"];
export const STREAM_MODES = ["off", "observe", "buffer"];

// /kinds 尚未返回时的兜底能力表，逐项对齐设计 §能力矩阵；加载完成后一律以服务端为准。
export const FALLBACK_KINDS: KindCapability[] = [
  {
    name: "keyword",
    actions: ["allow", "flag", "mask", "block"],
    supports_mask: true,
    events: EVENT_HOOKS,
    failure_modes: ["fail_closed"],
    default_failure_mode: "fail_closed",
    buffer_ok: false,
  },
  {
    name: "llm_judge",
    actions: ["allow", "flag", "block"],
    supports_mask: false,
    events: EVENT_HOOKS,
    failure_modes: [],
    default_failure_mode: "fail_open",
    buffer_ok: true,
  },
  {
    name: "decision_model",
    actions: ["allow", "flag", "block"],
    supports_mask: false,
    events: EVENT_HOOKS,
    failure_modes: ["fail_open", "fail_closed"],
    default_failure_mode: "fail_closed",
    buffer_ok: true,
  },
  {
    name: "http",
    actions: ["allow", "flag", "mask", "block"],
    supports_mask: true,
    events: EVENT_HOOKS,
    failure_modes: ["fail_open", "fail_closed"],
    default_failure_mode: "fail_closed",
    buffer_ok: false,
  },
];

export interface FormState {
  name: string;
  kind: string;
  enabled: boolean;
  event_hooks: string[];
  action: string;
  failure_mode: string;
  stream_mode: string;
  timeout_ms: number;
  config: GuardrailConfig;
  bindings: GuardrailBindingInput[];
}

export function capabilityFor(kinds: KindCapability[], kind: string): KindCapability {
  return kinds.find((item) => item.name === kind) ?? FALLBACK_KINDS.find((item) => item.name === kind) ?? {
    ...FALLBACK_KINDS[2],
    name: kind,
  };
}

/** 顶层 action 的可选值：mask 是规则级动作，http 不接受顶层 action。 */
export function topLevelActions(kind: string, capability: KindCapability): string[] {
  if (kind === "http") return [];
  if (kind === "llm_judge" || kind === "decision_model") return ["block", "log"];
  return capability.actions.filter((action) => action !== "mask");
}

/** 类型切换时清空不兼容字段：config 整体重置，动作/失败策略/流式模式按能力表收敛。 */
export function sanitizeForKind(state: FormState, kind: string, kinds: KindCapability[]): FormState {
  const capability = capabilityFor(kinds, kind);
  const actions = topLevelActions(kind, capability);
  return {
    ...state,
    kind,
    config: defaultConfig(kind),
    action: actions.includes(state.action) ? state.action : actions[0] ?? "block",
    failure_mode: capability.failure_modes.includes(state.failure_mode)
      ? state.failure_mode
      : capability.default_failure_mode,
    stream_mode: state.stream_mode === "buffer" && !capability.buffer_ok ? "observe" : state.stream_mode,
  };
}

/** 各类型的初始 config；键名严格取自对应 Kind 的 config 结构。 */
export function defaultConfig(kind: string): GuardrailConfig {
  switch (kind) {
    case "keyword":
      return { case_sensitive: false, mask_tag: "", words: [{ value: "", action: "block", description: "" }], patterns: [] };
    case "llm_judge":
      return { model_id: 0, criteria: [{ name: "", description: "", weight: 100 }], timeout: "" };
    case "decision_model":
      return { model_id: 0, checks: [], max_input_chars: 0, timeout: "" };
    case "http":
      return { url: "", credential_id: 0, timeout: "", max_concurrency: 0 };
    default:
      return {};
  }
}

/** 详情里的密钥类字段是掩码值，编辑保存时不能把掩码写回；http 的 header_secrets 因此剥离。 */
function cleanConfig(kind: string, config: GuardrailConfig): GuardrailConfig {
  if (kind !== "http") return config;
  const rest: GuardrailConfig = { ...config };
  delete rest.header_secrets;
  return rest;
}

export function buildWriteRequest(state: FormState): GuardrailInput {
  const input: GuardrailInput = {
    name: state.name.trim(),
    kind: state.kind,
    enabled: state.enabled,
    event_hooks: state.event_hooks,
    stream_mode: state.stream_mode,
    timeout_ms: state.timeout_ms,
    config: cleanConfig(state.kind, state.config),
    bindings: state.bindings,
  };
  // 「写了即拒绝」靠指针字段区分：http 不传 action，llm_judge 不传 failure_mode。
  if (state.kind !== "http") input.action = state.action;
  if (state.kind !== "llm_judge") input.failure_mode = state.failure_mode;
  return input;
}

export function validateForm(state: FormState): MessageKey | null {
  if (!state.name.trim() || !state.kind || state.event_hooks.length === 0) return "guardrail.required";
  if (state.timeout_ms < 100 || state.timeout_ms > 60000) return "guardrail.invalidTimeout";
  if (Object.keys(state.config).length === 0) return "guardrail.configRequired";
  return validateBindings(state.bindings);
}

function initialState(guardrail: Guardrail | null): FormState {
  const kind = guardrail?.kind ?? "keyword";
  return {
    name: guardrail?.name ?? "",
    kind,
    enabled: guardrail?.enabled ?? true,
    event_hooks: guardrail?.event_hooks ?? ["pre_call"],
    action: guardrail?.action ?? "block",
    failure_mode: guardrail?.failure_mode ?? "fail_closed",
    stream_mode: guardrail?.stream_mode ?? "observe",
    timeout_ms: guardrail?.timeout_ms ?? 5000,
    config: guardrail?.config ?? defaultConfig(kind),
    bindings: (guardrail?.bindings ?? []).map((binding) => ({
      scope: binding.scope,
      target_id: binding.target_id,
      enabled: binding.enabled,
    })),
  };
}

/** 按类型渲染配置表单；actions 来自能力表，mask 只在 supports_mask=true 时出现。 */
export function KindConfigFields({
  kind,
  capability,
  presets,
  config,
  onChange,
}: {
  kind: string;
  capability: KindCapability;
  presets: GuardrailPreset[];
  config: GuardrailConfig;
  onChange: (next: GuardrailConfig) => void;
}) {
  switch (kind) {
    case "keyword":
      return <KeywordConfig config={config} onChange={onChange} actions={capability.actions} presets={presets} />;
    case "llm_judge":
      return <JudgeConfig config={config} onChange={onChange} />;
    case "decision_model":
      return <DecisionConfig config={config} onChange={onChange} actions={capability.actions} />;
    case "http":
      return <HTTPConfig config={config} onChange={onChange} />;
    default:
      return null;
  }
}

export function GuardrailForm({ guardrail, onClose }: { guardrail: Guardrail | null; onClose: () => void }) {
  const { t } = useI18n();
  const [state, setState] = useState<FormState>(() => initialState(guardrail));
  const kinds = useKinds();
  const presets = usePresets();
  const capabilities = kinds.data?.items ?? FALLBACK_KINDS;
  const capability = capabilityFor(capabilities, state.kind);
  const actions = topLevelActions(state.kind, capability);
  const error = validateForm(state);

  const save = useApiMutation(
    [guardrailKeys.all],
    () =>
      guardrail
        ? guardrailApi.update(guardrail.id, buildWriteRequest(state))
        : guardrailApi.create(buildWriteRequest(state)),
    { successKey: "common.saved", onSuccess: onClose },
  );

  function patch(next: Partial<FormState>) {
    setState((current) => ({ ...current, ...next }));
  }

  return (
    <Drawer
      open
      title={guardrail ? t("guardrail.edit") : t("guardrail.new")}
      onClose={onClose}
      footer={
        <>
          <Button variant="secondary" onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button onClick={() => save.mutate()} disabled={save.isPending || error !== null}>
            {t("common.save")}
          </Button>
        </>
      }
    >
      <div className="space-y-3">
        <Field label={t("guardrail.name")}>
          <Input value={state.name} onChange={(e) => patch({ name: e.target.value })} />
        </Field>
        <Field label={t("guardrail.kind")}>
          <Select
            value={state.kind}
            aria-label={t("guardrail.kind")}
            onChange={(e) =>
              setState((current) => sanitizeForKind(current, e.target.value, capabilities))
            }
          >
            {capabilities.map((item) => (
              <option key={item.name} value={item.name}>
                {item.name}
              </option>
            ))}
          </Select>
        </Field>
        <div>
          <div className="mb-1 text-sm font-medium text-slate-700">{t("guardrail.events")}</div>
          {EVENT_HOOKS.map((event) => (
            <label key={event} className="mr-4 inline-flex items-center gap-1 text-sm">
              <input
                type="checkbox"
                checked={state.event_hooks.includes(event)}
                onChange={(e) =>
                  patch({
                    event_hooks: e.target.checked
                      ? [...state.event_hooks, event]
                      : state.event_hooks.filter((item) => item !== event),
                  })
                }
              />
              {event}
            </label>
          ))}
        </div>
        <label className="flex items-center gap-2 text-sm">
          <input type="checkbox" checked={state.enabled} onChange={(e) => patch({ enabled: e.target.checked })} />
          {t("common.enabled")}
        </label>
        <p className="text-xs text-slate-500">{t("guardrail.enabledNote")}</p>

        {actions.length > 0 ? (
          <Field
            label={t("guardrail.action")}
            hint={guardrail && !guardrail.action_effective ? t("guardrail.actionEffectiveHint") : undefined}
          >
            <Select
              value={state.action}
              aria-label={t("guardrail.action")}
              onChange={(e) => patch({ action: e.target.value })}
            >
              {actions.map((action) => (
                <option key={action} value={action}>
                  {action}
                </option>
              ))}
            </Select>
          </Field>
        ) : (
          <p className="rounded-md bg-slate-50 p-2 text-xs text-slate-600">{t("guardrail.actionHttpHint")}</p>
        )}

        {capability.failure_modes.length > 0 ? (
          <Field label={t("guardrail.failureMode")}>
            <Select
              value={state.failure_mode}
              aria-label={t("guardrail.failureMode")}
              onChange={(e) => patch({ failure_mode: e.target.value })}
            >
              {capability.failure_modes.map((mode) => (
                <option key={mode} value={mode}>
                  {mode}
                </option>
              ))}
            </Select>
          </Field>
        ) : (
          <p className="text-xs text-slate-500">{t("guardrail.failureModeJudgeHint")}</p>
        )}

        <Field label={t("guardrail.streamMode")} hint={state.stream_mode === "buffer" ? t("guardrail.streamModeHint") : undefined}>
          <Select
            value={state.stream_mode}
            aria-label={t("guardrail.streamMode")}
            onChange={(e) => patch({ stream_mode: e.target.value })}
          >
            {STREAM_MODES.map((mode) => (
              <option key={mode} value={mode}>
                {mode}
              </option>
            ))}
          </Select>
        </Field>
        <Field label={t("guardrail.timeoutMs")}>
          <Input
            type="number"
            min={100}
            max={60000}
            value={String(state.timeout_ms)}
            onChange={(e) => patch({ timeout_ms: Number(e.target.value) })}
          />
        </Field>

        <div>
          <div className="mb-1 text-sm font-medium text-slate-700">{t("guardrail.config")}</div>
          <KindConfigFields
            kind={state.kind}
            capability={capability}
            presets={presets.data?.items ?? []}
            config={state.config}
            onChange={(config) => patch({ config })}
          />
        </div>

        <BindingsEditor value={state.bindings} onChange={(bindings) => patch({ bindings })} />
        {error ? <p className="text-xs text-red-600">{t(error)}</p> : null}
      </div>
    </Drawer>
  );
}
