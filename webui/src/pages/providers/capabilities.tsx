import { Field, Input } from "@/components/ui/primitives";
import { useI18n } from "@/i18n";

// EFFORT_OPTIONS 是 reasoning_effort 的可选等级（升序）；与后端 model.effortLevelLadder 同口径。
export const EFFORT_OPTIONS = ["none", "minimal", "low", "medium", "high", "xhigh", "max"];

// CapabilityValues 是能力字段的草稿表示：两个上限用字符串承接（可填 128K / 1M，且能区分「空」与 0）。
export type CapabilityValues = {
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
export function CapabilityFields({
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
