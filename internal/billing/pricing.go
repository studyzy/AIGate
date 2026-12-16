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

package billing

import (
	"math"
	"math/bits"
)

// 计费组件常量，与存储层 ai_model_price_rates.component 的取值一一对应。
const (
	ComponentInput      = "input"
	ComponentOutput     = "output"
	ComponentCacheRead  = "cache_read"
	ComponentCacheWrite = "cache_write"
)

// BasePrice 是价目快照的 4 个基础单价，单位为「每百万 token 的纳元数」。
type BasePrice struct {
	Input, Output, CacheRead, CacheWrite int64
}

// Rate 是一行按（组件、时段、上下文最小 token 档位）覆盖基础价的扩展费率。
type Rate struct {
	Component        string
	Period           string
	ContextMinTokens int64
	AmountNanos      int64
}

// Tokens 是本次请求的四档 token 数：Input 为未命中缓存的输入，其余为各分项。
type Tokens struct {
	Input, CacheRead, CacheWrite, Output int64
}

// ToTokens 把上游的用量字段映射到四档计价口径（cache_write 单独成档，不再并入未命中）。
// 负数一律归零；cacheRead 不得超过 prompt，cacheWrite 不得超过剩余部分，
// Input 为 prompt 扣除 cacheRead 与 cacheWrite 后的部分。
func ToTokens(cacheRead, cacheWrite, prompt, completion int) Tokens {
	p := int64(prompt)
	if p < 0 {
		p = 0
	}
	cr := int64(cacheRead)
	if cr < 0 {
		cr = 0
	}
	cw := int64(cacheWrite)
	if cw < 0 {
		cw = 0
	}
	if cr > p {
		cr = p
	}
	if cw > p-cr {
		cw = p - cr
	}
	out := int64(completion)
	if out < 0 {
		out = 0
	}
	return Tokens{Input: p - cr - cw, CacheRead: cr, CacheWrite: cw, Output: out}
}

func baseAmount(b BasePrice, component string) int64 {
	switch component {
	case ComponentInput:
		return b.Input
	case ComponentOutput:
		return b.Output
	case ComponentCacheRead:
		return b.CacheRead
	case ComponentCacheWrite:
		return b.CacheWrite
	default:
		return 0
	}
}

// ResolveRate 先取满足 context_min_tokens <= promptTokens 的最大档位，同档精确 period 优先于空串通配；无候选回退 base。
func ResolveRate(base BasePrice, rates []Rate, component, period string, promptTokens int64) int64 {
	if promptTokens < 0 {
		promptTokens = 0
	}
	bestTier := int64(-1)
	bestIdx := -1
	for i := range rates {
		r := &rates[i]
		if r.Component != component || r.ContextMinTokens > promptTokens {
			continue
		}
		if period == "" {
			if r.Period != "" {
				continue
			}
		} else if r.Period != period && r.Period != "" {
			continue
		}
		if r.ContextMinTokens > bestTier {
			bestTier = r.ContextMinTokens
			bestIdx = i
		} else if r.ContextMinTokens == bestTier && bestIdx >= 0 &&
			period != "" && r.Period == period && rates[bestIdx].Period == "" {
			bestIdx = i
		}
	}
	if bestIdx >= 0 {
		return rates[bestIdx].AmountNanos
	}
	return baseAmount(base, component)
}

// CostNanos 按四档 token 数与对应单价计算金额（纳元）：
// Σ(该档 token 数 × 该档单价) / 1_000_000，全程整数；结果超出 int64 时饱和到 MaxInt64。
func CostNanos(t Tokens, base BasePrice, rates []Rate, period string) int64 {
	if t.Input < 0 || t.CacheRead < 0 || t.CacheWrite < 0 || t.Output < 0 {
		t = Tokens{}
	}
	prompt := t.Input + t.CacheRead + t.CacheWrite
	terms := [][2]int64{
		{t.Input, ResolveRate(base, rates, ComponentInput, period, prompt)},
		{t.CacheRead, ResolveRate(base, rates, ComponentCacheRead, period, prompt)},
		{t.CacheWrite, ResolveRate(base, rates, ComponentCacheWrite, period, prompt)},
		{t.Output, ResolveRate(base, rates, ComponentOutput, period, prompt)},
	}
	var sumHi, sumLo uint64
	for _, term := range terms {
		if term[0] == 0 || term[1] == 0 {
			continue
		}
		hi, lo := bits.Mul64(uint64(term[0]), uint64(term[1]))
		var carry uint64
		sumLo, carry = bits.Add64(sumLo, lo, 0)
		var carry2 uint64
		sumHi, carry2 = bits.Add64(sumHi, hi, carry)
		if carry2 != 0 {
			return math.MaxInt64
		}
		bhi, blo := bits.Mul64(math.MaxInt64, uint64(NanosPerMillionTokens))
		if sumHi > bhi || (sumHi == bhi && sumLo > blo) {
			return math.MaxInt64
		}
	}
	q, _ := bits.Div64(sumHi, sumLo, uint64(NanosPerMillionTokens))
	return int64(q)
}

// FromReportedCost 把上游自报的金额（币种单位）四舍五入换算为纳元。
// 这是本包唯一的浮点运算入口；NaN、Inf 与非正值返回 0，超出 int64 时饱和到 MaxInt64。
func FromReportedCost(cost float64) int64 {
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost <= 0 {
		return 0
	}
	scaled := math.Round(cost * float64(NanosPerUnit))
	if scaled >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(scaled)
}
