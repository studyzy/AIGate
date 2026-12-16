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

// 本文件实现 cost-based 策略：过滤上游限额后，按当前生效价目最低者选择候选。
// 复用 decision 的 priceCandidates 与 billing.ComparablePrice 比价口径，不调用决策模型。

import (
	"context"
	"encoding/json"
	"errors"
)

// strategyCostBased 是最低价策略的名字。
const strategyCostBased = "cost-based"

func init() { registerStrategy(costBasedStrategy{}) }

type costBasedStrategy struct{}

// Name 实现 Strategy。
func (costBasedStrategy) Name() string { return strategyCostBased }

// usesRuntimeMetrics 声明本策略需要运行态快照：超限过滤依赖 RPM/TPM。
func (costBasedStrategy) usesRuntimeMetrics() {}

// Describe 实现 Strategy：本策略没有配置项，字段列表为空。
func (costBasedStrategy) Describe() StrategyDescriptor {
	return StrategyDescriptor{
		Name:        strategyCostBased,
		Title:       "Cost based",
		Description: "Picks the candidate with the lowest effective price; candidates without an effective price come last, and ties keep candidate order.",
	}
}

// ValidateConfig 实现 Strategy：只接受空配置，未知字段一律拒绝。
func (costBasedStrategy) ValidateConfig(_ context.Context, raw string) (json.RawMessage, error) {
	if err := validateEmptyStrategyConfig(raw); err != nil {
		return nil, err
	}
	return json.RawMessage("{}"), nil
}

// Select 实现 Strategy：单候选短路 → 过滤上游限额 → 取价比价 → 价格最低者（同价保持候选输入顺序）。
//
// 冷却过滤已由调用方在 selectCandidate 统一完成，这里不重复。
func (costBasedStrategy) Select(
	ctx context.Context, _ json.RawMessage, in RouteInput, deps StrategyDeps,
) (RouteResult, error) {
	if len(in.Candidates) == 1 {
		return RouteResult{ProviderModelID: in.Candidates[0].ProviderModelID, Cause: string(causeSingleCandidate)}, nil
	}
	eligible := filterByUpstreamLimits(in.Candidates, in.Runtime, in.Request.EstimatedInputTokens)
	if len(eligible) == 0 {
		return RouteResult{}, errNoCandidateWithinLimits
	}
	priced, err := priceCandidates(ctx, eligible, in.Now, deps)
	if err != nil {
		return RouteResult{}, err
	}
	if len(priced) == 0 {
		return RouteResult{}, errors.New("no candidate with a comparable price")
	}
	chosen := priced[0]
	return RouteResult{
		ProviderModelID: chosen.candidate.ProviderModelID,
		Cause:           "cost_based",
		Detail: map[string]any{
			"cost_nanos": chosen.nanos,
			"priced":     chosen.ok,
		},
	}, nil
}
