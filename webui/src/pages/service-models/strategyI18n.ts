import type { RouterStrategyField } from "@/api/types";
import type { MessageKey } from "@/i18n/en";

export type Translate = (key: MessageKey, vars?: Record<string, string | number>) => string;

type FieldMessages = {
  title: MessageKey;
  description?: MessageKey;
};

type StrategyMessages = {
  title: MessageKey;
  description?: MessageKey;
  fields?: Record<string, FieldMessages>;
};

// 策略名、说明与字段文案由前端按策略名/字段 key 显式映射：t() 只接受字面量 key，
// 这样漏译会在编译期暴露；未收录的新策略回退到后端 Describe() 下发的英文文案。
const STRATEGY_MESSAGES: Record<string, StrategyMessages> = {
  decision: {
    title: "strategy.decision.title",
    description: "strategy.decision.description",
    fields: {
      decision_model_id: {
        title: "strategy.decision.field.decision_model_id.title",
        description: "strategy.decision.field.decision_model_id.description",
      },
      max_candidates: {
        title: "strategy.decision.field.max_candidates.title",
        description: "strategy.decision.field.max_candidates.description",
      },
      short_circuit_enabled: {
        title: "strategy.decision.field.short_circuit_enabled.title",
        description: "strategy.decision.field.short_circuit_enabled.description",
      },
      max_short_tokens: {
        title: "strategy.decision.field.max_short_tokens.title",
        description: "strategy.decision.field.max_short_tokens.description",
      },
      max_context_tokens: {
        title: "strategy.decision.field.max_context_tokens.title",
        description: "strategy.decision.field.max_context_tokens.description",
      },
      max_chars: {
        title: "strategy.decision.field.max_chars.title",
        description: "strategy.decision.field.max_chars.description",
      },
      timeout_ms: {
        title: "strategy.decision.field.timeout_ms.title",
        description: "strategy.decision.field.timeout_ms.description",
      },
      cooldown_seconds: {
        title: "strategy.decision.field.cooldown_seconds.title",
        description: "strategy.decision.field.cooldown_seconds.description",
      },
    },
  },
  "simple-shuffle": {
    title: "strategy.simple-shuffle.title",
    description: "strategy.simple-shuffle.description",
    fields: {
      weights: {
        title: "strategy.simple-shuffle.field.weights.title",
        description: "strategy.simple-shuffle.field.weights.description",
      },
      default_weight: {
        title: "strategy.simple-shuffle.field.default_weight.title",
        description: "strategy.simple-shuffle.field.default_weight.description",
      },
    },
  },
  "least-busy": {
    title: "strategy.least-busy.title",
    description: "strategy.least-busy.description",
  },
  "latency-based": {
    title: "strategy.latency-based.title",
    description: "strategy.latency-based.description",
    fields: {
      max_samples: {
        title: "strategy.latency-based.field.max_samples.title",
        description: "strategy.latency-based.field.max_samples.description",
      },
      buffer_percent: {
        title: "strategy.latency-based.field.buffer_percent.title",
        description: "strategy.latency-based.field.buffer_percent.description",
      },
    },
  },
  "usage-based": {
    title: "strategy.usage-based.title",
    description: "strategy.usage-based.description",
  },
  "cost-based": {
    title: "strategy.cost-based.title",
    description: "strategy.cost-based.description",
  },
};

export function strategyTitle(t: Translate, name: string, fallback?: string): string {
  const messages = STRATEGY_MESSAGES[name];
  if (messages) return t(messages.title);
  return fallback || name;
}

export function strategyDescription(
  t: Translate,
  name: string,
  fallback?: string,
): string | undefined {
  const messages = STRATEGY_MESSAGES[name];
  if (messages?.description) return t(messages.description);
  return fallback;
}

export function strategyFieldTitle(t: Translate, strategyName: string, field: RouterStrategyField): string {
  const messages = STRATEGY_MESSAGES[strategyName]?.fields?.[field.key];
  if (messages) return t(messages.title);
  return field.title;
}

export function strategyFieldDescription(
  t: Translate,
  strategyName: string,
  field: RouterStrategyField,
): string | undefined {
  const messages = STRATEGY_MESSAGES[strategyName]?.fields?.[field.key];
  if (messages?.description) return t(messages.description);
  return field.description;
}
