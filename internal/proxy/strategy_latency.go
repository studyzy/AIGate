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

// 本文件实现 latency-based 策略：过滤上游限额后，按最近 max_samples 个延迟样本的均值
// 比较候选；流式用 TTFT、非流式用 Total，对应序列为空回退另一序列，仍无样本按 0ms
// （新候选预热语义）；在最低均值 × (1 + buffer_percent%) 的范围内随机选一个。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// strategyLatency 是基于延迟策略的名字。
const strategyLatency = "latency-based"

// 延迟策略配置的默认值与边界（max_samples 与 routemetrics 的样本上限一致）。
const (
	latencyDefaultMaxSamples = 10
	latencyMinMaxSamples     = 1
	latencyMaxMaxSamples     = 50
	latencyMinBufferPercent  = 0
	latencyMaxBufferPercent  = 100
)

func init() { registerStrategy(latencyStrategy{}) }

// latencyConfig 是已解析的 latency-based 配置；缺省值由 parseLatencyConfig 补齐。
type latencyConfig struct {
	MaxSamples    int `json:"max_samples"`
	BufferPercent int `json:"buffer_percent"`
}

type latencyStrategy struct{}

// Name 实现 Strategy。
func (latencyStrategy) Name() string { return strategyLatency }

// usesRuntimeMetrics 声明本策略需要运行态快照：超限过滤依赖 RPM/TPM，选择依赖 TTFT/Total。
func (latencyStrategy) usesRuntimeMetrics() {}

// Describe 实现 Strategy：暴露 max_samples 与 buffer_percent 两个整数配置项。
func (latencyStrategy) Describe() StrategyDescriptor {
	minSamples, maxSamples := latencyMinMaxSamples, latencyMaxMaxSamples
	minBuffer, maxBuffer := latencyMinBufferPercent, latencyMaxBufferPercent
	return StrategyDescriptor{
		Name:        strategyLatency,
		Title:       "Latency based",
		Description: "Picks randomly among the candidates whose average latency is within buffer_percent of the lowest; streaming uses TTFT and non-streaming uses total latency.",
		Fields: []StrategyConfigField{
			{Key: "max_samples", Type: "int", Title: "Max samples",
				Description: "Number of most recent latency samples averaged per candidate.",
				Default:     latencyDefaultMaxSamples, Min: &minSamples, Max: &maxSamples},
			{Key: "buffer_percent", Type: "int", Title: "Buffer percent",
				Description: "Candidates within this percentage above the lowest average latency remain eligible.",
				Default:     latencyMinBufferPercent, Min: &minBuffer, Max: &maxBuffer},
		},
	}
}

// ValidateConfig 实现 Strategy：校验并规范化配置。
//
// 空输入等价 "{}"，规范化结果总是同时写出 max_samples 与 buffer_percent；
// 未知顶层字段、非对象、非 1..50 的 max_samples、非 0..100 的 buffer_percent 一律拒绝。
func (latencyStrategy) ValidateConfig(_ context.Context, raw string) (json.RawMessage, error) {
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
		case "max_samples", "buffer_percent":
		default:
			return nil, fmt.Errorf("invalid config: unknown field %q", k)
		}
	}
	cfg := latencyConfig{MaxSamples: latencyDefaultMaxSamples, BufferPercent: latencyMinBufferPercent}
	if v, ok := in["max_samples"]; ok {
		n, ok := shuffleInt(v)
		if !ok || n < latencyMinMaxSamples || n > latencyMaxMaxSamples {
			return nil, errors.New("invalid config: max_samples must be an integer between 1 and 50")
		}
		cfg.MaxSamples = n
	}
	if v, ok := in["buffer_percent"]; ok {
		n, ok := shuffleInt(v)
		if !ok || n < latencyMinBufferPercent || n > latencyMaxBufferPercent {
			return nil, errors.New("invalid config: buffer_percent must be an integer between 0 and 100")
		}
		cfg.BufferPercent = n
	}
	out, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return out, nil
}

// parseLatencyConfig 读取落库配置并对缺省/非法值做容错（写入前已由 ValidateConfig 校验）。
func parseLatencyConfig(raw json.RawMessage) latencyConfig {
	cfg := latencyConfig{MaxSamples: latencyDefaultMaxSamples, BufferPercent: latencyMinBufferPercent}
	if len(raw) == 0 {
		return cfg
	}
	var in struct {
		MaxSamples    *int `json:"max_samples"`
		BufferPercent *int `json:"buffer_percent"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return cfg
	}
	if in.MaxSamples != nil && *in.MaxSamples >= latencyMinMaxSamples && *in.MaxSamples <= latencyMaxMaxSamples {
		cfg.MaxSamples = *in.MaxSamples
	}
	if in.BufferPercent != nil && *in.BufferPercent >= latencyMinBufferPercent && *in.BufferPercent <= latencyMaxBufferPercent {
		cfg.BufferPercent = *in.BufferPercent
	}
	return cfg
}

// candidateAvgLatency 计算候选的平均延迟（毫秒）：流式取 TTFT、非流式取 Total；
// 对应序列为空时回退另一序列，两者都无样本时返回 0（预热语义）。
// maxSamples 取最近的尾部样本；样本单位为毫秒。
func candidateAvgLatency(rt CandidateRuntime, streaming bool, maxSamples int) float64 {
	samples, fallback := rt.Total, rt.TTFT
	if streaming {
		samples, fallback = rt.TTFT, rt.Total
	}
	if len(samples) == 0 {
		samples = fallback
	}
	if len(samples) == 0 {
		return 0
	}
	if maxSamples > 0 && len(samples) > maxSamples {
		samples = samples[len(samples)-maxSamples:]
	}
	var sum int64
	for _, v := range samples {
		sum += v
	}
	return float64(sum) / float64(len(samples))
}

// Select 实现 Strategy：过滤上游限额 → 单候选短路 → 计算各候选平均延迟 →
// 取最低值 × (1 + buffer_percent%) 为阈值，在阈值内的候选里随机选一个。
//
// 冷却过滤已由调用方在 selectCandidate 统一完成，这里不重复。
func (latencyStrategy) Select(
	_ context.Context, raw json.RawMessage, in RouteInput, _ StrategyDeps,
) (RouteResult, error) {
	cfg := parseLatencyConfig(raw)
	eligible := filterByUpstreamLimits(in.Candidates, in.Runtime, in.Request.EstimatedInputTokens)
	if len(eligible) == 0 {
		return RouteResult{}, errNoCandidateWithinLimits
	}
	if len(eligible) == 1 {
		return RouteResult{ProviderModelID: eligible[0].ProviderModelID, Cause: string(causeSingleCandidate)}, nil
	}
	averages := make([]float64, len(eligible))
	lowest := averages[0]
	for i, c := range eligible {
		averages[i] = candidateAvgLatency(in.Runtime[c.ProviderModelID], in.Request.Streaming, cfg.MaxSamples)
		if i == 0 || averages[i] < lowest {
			lowest = averages[i]
		}
	}
	threshold := lowest * (1 + float64(cfg.BufferPercent)/100)
	within := make([]int, 0, len(eligible))
	for i, avg := range averages {
		if avg <= threshold {
			within = append(within, i)
		}
	}
	chosen := within[randIntn(in, len(within))]
	return RouteResult{
		ProviderModelID: eligible[chosen].ProviderModelID,
		Cause:           "latency_based",
		Detail: map[string]any{
			"avg_latency_ms":    averages[chosen],
			"lowest_latency_ms": lowest,
		},
	}, nil
}
