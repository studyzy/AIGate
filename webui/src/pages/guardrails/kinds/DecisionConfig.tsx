import { useModels, type GuardrailConfig } from "@/api/guardrails";
import { Button, Field, Input, Select } from "@/components/ui/primitives";
import { useI18n } from "@/i18n";

// decision_model 的 config 对齐 internal/guardrail/decision/decision.go。
interface Check {
  name: string;
  instructions: string;
  threshold?: number | null;
  action: string;
}

function asChecks(value: unknown): Check[] {
  return Array.isArray(value) ? (value as Check[]) : [];
}

export function DecisionConfig({
  config,
  onChange,
  actions,
}: {
  config: GuardrailConfig;
  onChange: (next: GuardrailConfig) => void;
  actions: string[];
}) {
  const { t } = useI18n();
  const models = useModels();
  const checks = asChecks(config.checks);

  function patchCheck(index: number, patch: Partial<Check>) {
    onChange({ ...config, checks: checks.map((c, i) => (i === index ? { ...c, ...patch } : c)) });
  }

  return (
    <div className="space-y-3">
      <Field label={t("decision.model")}>
        <Select
          value={String(config.model_id ?? 0)}
          onChange={(e) => onChange({ ...config, model_id: Number(e.target.value) })}
        >
          <option value="0">—</option>
          {(models.data?.models ?? []).map((model) => (
            <option key={model.id} value={model.id}>
              {model.model_name || model.model_id} (#{model.id})
            </option>
          ))}
        </Select>
      </Field>
      <div className="grid grid-cols-2 gap-2">
        <Field label={t("decision.maxInputChars")}>
          <Input
            type="number"
            value={String(config.max_input_chars ?? 0)}
            onChange={(e) => onChange({ ...config, max_input_chars: Number(e.target.value) })}
          />
        </Field>
        <Field label={t("decision.timeout")} hint={"10s"}>
          <Input value={String(config.timeout ?? "")} onChange={(e) => onChange({ ...config, timeout: e.target.value })} />
        </Field>
      </div>

      <div>
        <div className="mb-1 text-sm font-medium text-slate-700">{t("decision.checks")}</div>
        {checks.map((check, index) => (
          <div key={index} className="mb-2 rounded-md border border-slate-200 p-2">
            <div className="grid grid-cols-2 gap-2">
              <Field label={t("decision.checkName")}>
                <Input value={check.name ?? ""} onChange={(e) => patchCheck(index, { name: e.target.value })} />
              </Field>
              <Field label={t("decision.checkAction")}>
                <Select
                  value={check.action ?? ""}
                  data-testid={"decision-check-action-" + index}
                  onChange={(e) => patchCheck(index, { action: e.target.value })}
                >
                  {actions.map((action) => (
                    <option key={action} value={action}>
                      {action}
                    </option>
                  ))}
                </Select>
              </Field>
            </div>
            <div className="mt-2">
              <Field label={t("decision.checkInstructions")}>
                <Input
                  value={check.instructions ?? ""}
                  onChange={(e) => patchCheck(index, { instructions: e.target.value })}
                />
              </Field>
            </div>
            <div className="mt-2">
              <Field label={t("decision.checkThreshold")}>
                <Input
                  type="number"
                  value={check.threshold === undefined || check.threshold === null ? "" : String(check.threshold)}
                  onChange={(e) =>
                    patchCheck(index, { threshold: e.target.value === "" ? undefined : Number(e.target.value) })
                  }
                />
              </Field>
            </div>
            <Button
              variant="ghost"
              className="mt-1 text-red-600"
              onClick={() => onChange({ ...config, checks: checks.filter((_, i) => i !== index) })}
            >
              {t("guardrail.binding.remove")}
            </Button>
          </div>
        ))}
        <Button
          variant="secondary"
          onClick={() =>
            onChange({
              ...config,
              checks: [...checks, { name: "", instructions: "", action: "block" }],
            })
          }
        >
          {t("decision.addCheck")}
        </Button>
      </div>
    </div>
  );
}
