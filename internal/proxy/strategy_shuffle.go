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

// 本文件实现 simple-shuffle 策略：按路由实例（service_models）的 routing_strategy_args
// 里的权重对候选做加权随机。权重按 provider_model_id 配置，未列出的候选使用 default_weight。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// strategySimpleShuffle 是加权随机策略的名字（自动创建的 ServiceModel 默认使用它）。
const strategySimpleShuffle = "simple-shuffle"

func init() { registerStrategy(shuffleStrategy{}) }

// shuffleConfig 是已解析的 simple-shuffle 配置；DefaultWeight 恒为正数（缺省 1）。
type shuffleConfig struct {
	Weights       map[string]int
	DefaultWeight int
}

type shuffleStrategy struct{}

// Name 实现 Strategy。
func (shuffleStrategy) Name() string { return strategySimpleShuffle }

// usesRuntimeMetrics 声明本策略需要运行态快照：超限过滤依赖 RPM/TPM。
func (shuffleStrategy) usesRuntimeMetrics() {}

// Describe 实现 Strategy：weights 用 json 类型，由 WebUI 渲染为 JSON 文本域。
func (shuffleStrategy) Describe() StrategyDescriptor {
	min1, max10000 := 1, 10000
	return StrategyDescriptor{
		Name:        strategySimpleShuffle,
		Title:       "Weighted shuffle",
		Description: "Picks a candidate by weight configured on this routing instance (routing_strategy_args.weights).",
		Fields: []StrategyConfigField{
			{Key: "weights", Type: "json", Title: "Weights",
				Description: `JSON object mapping provider_model_id to 1..10000, e.g. {"12":3,"13":1}`,
				Default:     map[string]int{}},
			{Key: "default_weight", Type: "int", Title: "Default weight", Default: 1, Min: &min1, Max: &max10000},
		},
	}
}

// ValidateConfig 实现 Strategy：校验并规范化配置。
//
// 空输入等价 "{}"，规范化结果总是同时写出 weights 与 default_weight；
// 未知顶层字段、非对象、非正整数 key、非 1..10000 整数权重一律拒绝。
func (shuffleStrategy) ValidateConfig(_ context.Context, raw string) (json.RawMessage, error) {
	if raw == "" {
		raw = "{}"
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var in map[string]any
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	if in == nil {
		return nil, errors.New("invalid config: must be a JSON object")
	}
	// 拒绝对象之后的尾随数据（"{} {}" 之类）。
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("invalid config: unexpected data after JSON object")
	}
	for k := range in {
		switch k {
		case "weights", "default_weight":
		default:
			return nil, fmt.Errorf("invalid config: unknown field %q", k)
		}
	}
	weights := map[string]int{}
	if v, ok := in["weights"]; ok {
		obj, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("invalid config: weights must be a JSON object")
		}
		for k, val := range obj {
			if _, ok := shuffleProviderModelKey(k); !ok {
				return nil, fmt.Errorf("invalid config: weights key %q must be a positive provider_model_id", k)
			}
			w, ok := shuffleInt(val)
			if !ok || w < 1 || w > 10000 {
				return nil, fmt.Errorf("invalid config: weights[%q] must be an integer between 1 and 10000", k)
			}
			weights[k] = w
		}
	}
	defaultWeight := 1
	if v, ok := in["default_weight"]; ok {
		w, ok := shuffleInt(v)
		if !ok || w < 1 || w > 10000 {
			return nil, errors.New("invalid config: default_weight must be an integer between 1 and 10000")
		}
		defaultWeight = w
	}
	out, err := json.Marshal(struct {
		Weights       map[string]int `json:"weights"`
		DefaultWeight int            `json:"default_weight"`
	}{Weights: weights, DefaultWeight: defaultWeight})
	if err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return out, nil
}

// shuffleProviderModelKey 校验 weights 的 key 是规范的十进制正整数（provider_model_id）：
// 接受 "1"、"12"，拒绝 "0"、"-1"、"+1"、"01"、" 1"、非数字与 uint 溢出。
func shuffleProviderModelKey(k string) (uint, bool) {
	if k == "" || k[0] == '0' || k[0] == '+' || k[0] == '-' {
		return 0, false
	}
	u, err := strconv.ParseUint(k, 10, strconv.IntSize)
	if err != nil {
		return 0, false
	}
	if strconv.FormatUint(u, 10) != k {
		return 0, false
	}
	return uint(u), true
}

// shuffleInt 把 JSON 数字解析为 int：拒绝小数、指数、字符串与非数字，溢出由 Atoi 拒绝。
func shuffleInt(v any) (int, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(num.String())
	if err != nil {
		return 0, false
	}
	return n, true
}

// parseShuffleConfig 读取落库配置并对缺省/非法值做容错（写入前已由 ValidateConfig 校验）。
func parseShuffleConfig(raw json.RawMessage) shuffleConfig {
	cfg := shuffleConfig{Weights: map[string]int{}, DefaultWeight: 1}
	if len(raw) == 0 {
		return cfg
	}
	var in struct {
		Weights       map[string]int `json:"weights"`
		DefaultWeight *int           `json:"default_weight"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return cfg
	}
	if in.Weights != nil {
		cfg.Weights = in.Weights
	}
	if in.DefaultWeight != nil && *in.DefaultWeight > 0 {
		cfg.DefaultWeight = *in.DefaultWeight
	}
	return cfg
}

// Select 实现 Strategy：过滤上游限额 → 单候选短路 → 按 provider_model_id 权重加权随机。
//
// 冷却过滤已由调用方在 selectCandidate 统一完成，这里不重复。
func (shuffleStrategy) Select(
	_ context.Context, raw json.RawMessage, in RouteInput, _ StrategyDeps,
) (RouteResult, error) {
	if len(in.Candidates) == 0 {
		return RouteResult{}, errNoCandidateWithinLimits
	}
	cfg := parseShuffleConfig(raw)
	eligible := filterByUpstreamLimits(in.Candidates, in.Runtime, in.Request.EstimatedInputTokens)
	if len(eligible) == 0 {
		return RouteResult{}, errNoCandidateWithinLimits
	}
	if len(eligible) == 1 {
		return RouteResult{ProviderModelID: eligible[0].ProviderModelID, Cause: string(causeSingleCandidate)}, nil
	}
	total := 0
	weights := make([]int, len(eligible))
	for i, c := range eligible {
		w := cfg.DefaultWeight
		if v, ok := cfg.Weights[strconv.FormatUint(uint64(c.ProviderModelID), 10)]; ok {
			w = v
		}
		if w <= 0 {
			w = 1
		}
		weights[i] = w
		total += w
	}
	pick := randIntn(in, total)
	cum := 0
	for i, w := range weights {
		cum += w
		if pick < cum {
			return RouteResult{
				ProviderModelID: eligible[i].ProviderModelID,
				Cause:           "simple_shuffle",
				Detail:          map[string]any{"weight": w, "default_weight": cfg.DefaultWeight},
			}, nil
		}
	}
	return RouteResult{ProviderModelID: eligible[0].ProviderModelID, Cause: "simple_shuffle"}, nil
}
