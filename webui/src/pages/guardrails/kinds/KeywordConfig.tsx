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
  const tokenizeRaw = config.tokenize as { session_ttl?: string; request_ttl?: string } | undefined;
  const tokenize = tokenizeRaw ?? {};

  function patchTokenize(patch: { session_ttl?: string; request_ttl?: string }) {
    const merged = { ...tokenize, ...patch };
    const next: { session_ttl?: string; request_ttl?: string } = {};
    if (merged.session_ttl) next.session_ttl = merged.session_ttl;
    if (merged.request_ttl) next.request_ttl = merged.request_ttl;
    onChange({ ...config, tokenize: Object.keys(next).length > 0 ? next : undefined });
  }
  // actions 是规则级合法动作（block/mask/log/tokenize，mask 另受 supports_mask 门禁），
  // 不是能力表的「可返回动作」。
  const fallbackAction = actions.includes("block") ? "block" : actions[0] ?? "block";

  // 预置自带 action 是大写（MASK/BLOCK），且在加载期优先于引用处动作；
  // UI 必须回显并落到 pattern.action，否则「显示 block、实际执行 mask」。
  function presetAction(name: string): string {
    const preset = presets.find((item) => item.name === name);
    const normalized = (preset?.default_action ?? "").trim().toLowerCase();
    return actions.includes(normalized) ? normalized : "";
  }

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
          <div key={index} className="mb-2 rounded-md border border-line p-2">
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
          <div key={index} className="mb-2 rounded-md border border-line p-2">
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
              <Field
                label={t("keyword.patternPreset")}
                hint={
                  presets.find((item) => item.name === pattern.preset)?.default_action
                    ? t("keyword.presetDefaultAction", {
                        action: presets.find((item) => item.name === pattern.preset)?.default_action ?? "",
                      })
                    : undefined
                }
              >
                <Select
                  value={pattern.preset ?? ""}
                  onChange={(e) => {
                    const name = e.target.value;
                    // preset 与 name/regex 互斥；预置自带动作优先，回显并落到规则动作。
                    patchPattern(index, {
                      preset: name,
                      regex: "",
                      name: "",
                      action: presetAction(name) || fallbackAction,
                    });
                  }}
                >
                  <option value="">—</option>
                  {presets.map((preset) => (
                    <option key={preset.name} value={preset.name}>
                      {preset.name} · {preset.category}
                      {preset.default_action ? " · " + preset.default_action : ""}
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

      <div className="grid grid-cols-2 gap-2">
        <Field label={t("keyword.tokenizeSessionTtl")} hint={t("keyword.tokenizeTtlHint")}>
          <Input
            value={tokenize.session_ttl ?? ""}
            onChange={(e) => patchTokenize({ session_ttl: e.target.value })}
            placeholder="30m"
          />
        </Field>
        <Field label={t("keyword.tokenizeRequestTtl")}>
          <Input
            value={tokenize.request_ttl ?? ""}
            onChange={(e) => patchTokenize({ request_ttl: e.target.value })}
            placeholder="5m"
          />
        </Field>
      </div>
    </div>
  );
}
