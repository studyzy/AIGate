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

// 本文件实现 least-busy 策略：过滤上游限额后选在途请求数最少的候选，并列时随机。

import (
	"context"
	"encoding/json"

	"aigate/internal/model"
)

// strategyLeastBusy 是最少在途数策略的名字。
const strategyLeastBusy = "least-busy"

func init() { registerStrategy(leastBusyStrategy{}) }

type leastBusyStrategy struct{}

// Name 实现 Strategy。
func (leastBusyStrategy) Name() string { return strategyLeastBusy }

// usesRuntimeMetrics 声明本策略需要运行态快照：超限过滤依赖 RPM/TPM，选择依赖 Inflight。
func (leastBusyStrategy) usesRuntimeMetrics() {}

// Describe 实现 Strategy：本策略没有配置项，字段列表为空。
func (leastBusyStrategy) Describe() StrategyDescriptor {
	return StrategyDescriptor{
		Name:        strategyLeastBusy,
		Title:       "Least busy",
		Description: "Picks the candidate with the fewest inflight requests; ties are broken at random.",
	}
}

// ValidateConfig 实现 Strategy：只接受空配置，未知字段一律拒绝。
func (leastBusyStrategy) ValidateConfig(_ context.Context, raw string) (json.RawMessage, error) {
	if err := validateEmptyStrategyConfig(raw); err != nil {
		return nil, err
	}
	return json.RawMessage("{}"), nil
}

// Select 实现 Strategy：过滤上游限额 → 单候选短路 → 在途数最小者（并列随机）。
//
// 冷却过滤已由调用方在 selectCandidate 统一完成，这里不重复。
func (leastBusyStrategy) Select(
	_ context.Context, _ json.RawMessage, in RouteInput, _ StrategyDeps,
) (RouteResult, error) {
	eligible := filterByUpstreamLimits(in.Candidates, in.Runtime, in.Request.EstimatedInputTokens)
	if len(eligible) == 0 {
		return RouteResult{}, errNoCandidateWithinLimits
	}
	if len(eligible) == 1 {
		return RouteResult{ProviderModelID: eligible[0].ProviderModelID, Cause: string(causeSingleCandidate)}, nil
	}
	minInflight := in.Runtime[eligible[0].ProviderModelID].Inflight
	for _, c := range eligible[1:] {
		if v := in.Runtime[c.ProviderModelID].Inflight; v < minInflight {
			minInflight = v
		}
	}
	tied := make([]model.Candidate, 0, len(eligible))
	for _, c := range eligible {
		if in.Runtime[c.ProviderModelID].Inflight == minInflight {
			tied = append(tied, c)
		}
	}
	chosen := tied[randIntn(in, len(tied))]
	return RouteResult{
		ProviderModelID: chosen.ProviderModelID,
		Cause:           "least_busy",
		Detail:          map[string]any{"inflight": minInflight},
	}, nil
}
