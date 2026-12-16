//
//
// Tencent is pleased to support the open source community by making Tencent Cloud AIGate available.
//
// Copyright (C) 2026 Tencent.
// All rights reserved.
//
// If you have downloaded a copy of the Tencent Cloud AIGate source code from Tencent,
// please note that Tencent Cloud AIGate source code is licensed under the Apache 2.0 License,
// A copy of the Apache 2.0 License is included in this file.
//
//

package proxy

// 本文件实现 usage-based 策略：过滤上游限额后，选当前 1 分钟窗口 TPM 用量最低的候选。
// RPM/TPM 来自调用方注入的 ratelimit 快照（与上游限流同一计数器），并列时按候选顺序随机。

import (
	"context"
	"encoding/json"

	"aigate/internal/model"
)

// strategyUsageBased 是最低用量策略的名字。
const strategyUsageBased = "usage-based"

func init() { registerStrategy(usageBasedStrategy{}) }

type usageBasedStrategy struct{}

// Name 实现 Strategy。
func (usageBasedStrategy) Name() string { return strategyUsageBased }

// usesRuntimeMetrics 声明本策略需要运行态快照：超限过滤依赖 RPM/TPM，选择依赖 TPM。
func (usageBasedStrategy) usesRuntimeMetrics() {}

// Describe 实现 Strategy：本策略没有配置项，字段列表为空。
func (usageBasedStrategy) Describe() StrategyDescriptor {
	return StrategyDescriptor{
		Name:        strategyUsageBased,
		Title:       "Usage based",
		Description: "Picks the candidate with the lowest TPM usage in the current 1-minute window; ties are broken at random.",
	}
}

// ValidateConfig 实现 Strategy：只接受空配置，未知字段一律拒绝。
func (usageBasedStrategy) ValidateConfig(_ context.Context, raw string) (json.RawMessage, error) {
	if err := validateEmptyStrategyConfig(raw); err != nil {
		return nil, err
	}
	return json.RawMessage("{}"), nil
}

// Select 实现 Strategy：过滤上游限额 → 单候选短路 → TPM 用量最低者（并列随机）。
//
// 冷却过滤已由调用方在 selectCandidate 统一完成，这里不重复。
func (usageBasedStrategy) Select(
	_ context.Context, _ json.RawMessage, in RouteInput, _ StrategyDeps,
) (RouteResult, error) {
	eligible := filterByUpstreamLimits(in.Candidates, in.Runtime, in.Request.EstimatedInputTokens)
	if len(eligible) == 0 {
		return RouteResult{}, errNoCandidateWithinLimits
	}
	if len(eligible) == 1 {
		return RouteResult{ProviderModelID: eligible[0].ProviderModelID, Cause: string(causeSingleCandidate)}, nil
	}
	minTPM := in.Runtime[eligible[0].ProviderModelID].TPM
	for _, c := range eligible[1:] {
		if v := in.Runtime[c.ProviderModelID].TPM; v < minTPM {
			minTPM = v
		}
	}
	tied := make([]model.Candidate, 0, len(eligible))
	for _, c := range eligible {
		if in.Runtime[c.ProviderModelID].TPM == minTPM {
			tied = append(tied, c)
		}
	}
	chosen := tied[randIntn(in, len(tied))]
	chosenRT := in.Runtime[chosen.ProviderModelID]
	return RouteResult{
		ProviderModelID: chosen.ProviderModelID,
		Cause:           "usage_based",
		Detail: map[string]any{
			"tpm": minTPM,
			"rpm": chosenRT.RPM,
		},
	}, nil
}
