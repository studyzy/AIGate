import type { GuardrailConfig, GuardrailPreset } from "@/api/guardrails";
import { Button, Field, Input, Select } from "@/components/ui/primitives";
import { useI18n } from "@/i18n";

// keyword 的 config 对齐 internal/guardrail/keyword/keyword.go 的 config 结构。
interface WordRule {
  value: string;
  action: string;
  description?: string;
}

interface PatternRule {
  name: string;
  regex?: string;
  preset?: string;
  action: string;
}

function asWords(value: unknown): WordRule[] {
  return Array.isArray(value) ? (value as WordRule[]) : [];
}

function asPatterns(value: unknown): PatternRule[] {
  return Array.isArray(value) ? (value as PatternRule[]) : [];
}

export function KeywordConfig({
  config,
  onChange,
  actions,
  presets,
}: {
  config: GuardrailConfig;
  onChange: (next: GuardrailConfig) => void;
  actions: string[];
  presets: GuardrailPreset[];
}) {
  const { t } = useI18n();
  const words = asWords(config.words);
  const patterns = asPatterns(config.patterns);
  // mask 只会出现在能力表 supports_mask=true 的类型的 actions 里，这里不额外硬编码。
  const fallbackAction = actions.includes("block") ? "block" : actions[0] ?? "block";

  function patchWord(index: number, patch: Partial<WordRule>) {
    onChange({
      ...config,
      words: words.map((w, i) => (i === index ? { ...w, ...patch } : w)),
    });
  }

  function patchPattern(index: number, patch: Partial<PatternRule>) {
    onChange({
      ...config,
      patterns: patterns.map((p, i) => (i === index ? { ...p, ...patch } : p)),
    });
  }

  return (
    <div className="space-y-3">
      <label className="flex items-center gap-2 text-sm">
        <input
          type="checkbox"
          checked={config.case_sensitive === true}
          onChange={(e) => onChange({ ...config, case_sensitive: e.target.checked })}
        />
        {t("keyword.caseSensitive")}
      </label>
      <Field label={t("keyword.maskTag")}>
        <Input
          value={String(config.mask_tag ?? "")}
          onChange={(e) => onChange({ ...config, mask_tag: e.target.value })}
          placeholder="[{pattern_name}_REDACTED]"
        />
      </Field>

      <div>
        <div className="mb-1 text-sm font-medium text-slate-700">{t("keyword.words")}</div>
        {words.map((word, index) => (
          <div key={index} className="mb-2 rounded-md border border-slate-200 p-2">
            <Field label={t("keyword.ruleValue")}>
              <Input value={word.value ?? ""} onChange={(e) => patchWord(index, { value: e.target.value })} />
            </Field>
            <div className="mt-2 grid grid-cols-2 gap-2">
              <Field label={t("keyword.ruleAction")}>
                <Select
                  value={word.action ?? ""}
                  onChange={(e) => patchWord(index, { action: e.target.value })}
                  data-testid={"keyword-word-action-" + index}
                >
                  {actions.map((action) => (
                    <option key={action} value={action}>
                      {action}
                    </option>
                  ))}
                </Select>
              </Field>
              <Field label={t("keyword.ruleDescription")}>
                <Input
                  value={word.description ?? ""}
                  onChange={(e) => patchWord(index, { description: e.target.value })}
                />
              </Field>
            </div>
            <Button
              variant="ghost"
              className="mt-1 text-red-600"
              onClick={() => onChange({ ...config, words: words.filter((_, i) => i !== index) })}
            >
              {t("keyword.remove")}
            </Button>
          </div>
        ))}
        <Button
          variant="secondary"
          onClick={() =>
            onChange({ ...config, words: [...words, { value: "", action: fallbackAction, description: "" }] })
          }
        >
          {t("keyword.addWord")}
        </Button>
      </div>

      <div>
        <div className="mb-1 text-sm font-medium text-slate-700">{t("keyword.patterns")}</div>
        {patterns.map((pattern, index) => (
          <div key={index} className="mb-2 rounded-md border border-slate-200 p-2">
            <div className="grid grid-cols-2 gap-2">
              <Field label={t("keyword.patternName")}>
                <Input
                  value={pattern.name ?? ""}
                  onChange={(e) => patchPattern(index, { name: e.target.value })}
                />
              </Field>
              <Field label={t("keyword.ruleAction")}>
                <Select
                  value={pattern.action ?? ""}
                  onChange={(e) => patchPattern(index, { action: e.target.value })}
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
              <Field label={t("keyword.patternRegex")}>
                <Input
                  value={pattern.regex ?? ""}
                  onChange={(e) => patchPattern(index, { regex: e.target.value, preset: "" })}
                />
              </Field>
            </div>
            <div className="mt-2">
              <Field label={t("keyword.patternPreset")}>
                <Select
                  value={pattern.preset ?? ""}
                  onChange={(e) => patchPattern(index, { preset: e.target.value, regex: "" })}
                >
                  <option value="">—</option>
                  {presets.map((preset) => (
                    <option key={preset.name} value={preset.name}>
                      {preset.name} · {preset.category}
                      {preset.embedded ? " · " + t("keyword.presetEmbedded") : ""}
                      {preset.contextual ? " · " + t("keyword.presetContextual") : ""}
                    </option>
                  ))}
                </Select>
              </Field>
            </div>
            <Button
              variant="ghost"
              className="mt-1 text-red-600"
              onClick={() => onChange({ ...config, patterns: patterns.filter((_, i) => i !== index) })}
            >
              {t("keyword.remove")}
            </Button>
          </div>
        ))}
        <Button
          variant="secondary"
          onClick={() =>
            onChange({
              ...config,
              patterns: [...patterns, { name: "", action: fallbackAction, regex: "", preset: "" }],
            })
          }
        >
          {t("keyword.addPattern")}
        </Button>
      </div>
    </div>
  );
}
