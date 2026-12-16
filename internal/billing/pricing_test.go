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

package billing_test

import (
	"math"
	"testing"

	"aigate/internal/billing"
)

func TestToTokens_FourComponentsWithClamps(t *testing.T) {
	got := billing.ToTokens(300, 200, 1000, 50)
	if got.CacheRead != 300 || got.CacheWrite != 200 || got.Input != 500 || got.Output != 50 {
		t.Fatalf("ToTokens = %+v", got)
	}
	got = billing.ToTokens(800, 500, 1000, 0)
	if got.CacheRead != 800 || got.CacheWrite != 200 || got.Input != 0 {
		t.Fatalf("overflow clamp = %+v", got)
	}
	got = billing.ToTokens(-5, -7, -10, -3)
	if got != (billing.Tokens{}) {
		t.Fatalf("negative clamp = %+v", got)
	}
}

func TestResolveRate_Precedence(t *testing.T) {
	base := billing.BasePrice{Input: 1, Output: 7}
	rates := []billing.Rate{
		{Component: "input", Period: "", ContextMinTokens: 128000, AmountNanos: 20},
		{Component: "input", Period: "peak", ContextMinTokens: 0, AmountNanos: 10},
		{Component: "input", Period: "peak", ContextMinTokens: 128000, AmountNanos: 30},
		{Component: "output", Period: "peak", ContextMinTokens: 256000, AmountNanos: 99},
	}
	// 同档位精确 period 优先于空串通配：peak 128k=30 压过 wildcard 128k=20。
	if got := billing.ResolveRate(base, rates, "input", "peak", 200000); got != 30 {
		t.Fatalf("same-tier exact beats wildcard = %d, want 30", got)
	}
	// 高上下文无关 period 的档位优先于低上下文精确 period：128k 通配 20 压过 peak 0 档 10。
	tierBeatsPeriod := []billing.Rate{
		{Component: "input", Period: "", ContextMinTokens: 128000, AmountNanos: 20},
		{Component: "input", Period: "peak", ContextMinTokens: 0, AmountNanos: 10},
	}
	if got := billing.ResolveRate(base, tierBeatsPeriod, "input", "peak", 200000); got != 20 {
		t.Fatalf("tier beats period = %d, want 20", got)
	}
	if got := billing.ResolveRate(base, rates, "input", "peak", 100000); got != 10 {
		t.Fatalf("peak tier 0 at prompt 100k = %d, want 10", got)
	}
	if got := billing.ResolveRate(base, rates, "input", "offpeak", 200000); got != 20 {
		t.Fatalf("wildcard 128k eligible for offpeak = %d, want 20", got)
	}
	if got := billing.ResolveRate(base, rates, "input", "", 200000); got != 20 {
		t.Fatalf("disabled period matches only wildcard = %d, want 20", got)
	}
	if got := billing.ResolveRate(base, rates, "output", "peak", 200000); got != 7 {
		t.Fatalf("no eligible tier falls back to base = %d, want 7", got)
	}
}

func TestResolveRate_NegativePromptClamped(t *testing.T) {
	base := billing.BasePrice{Input: 5}
	rates := []billing.Rate{{Component: "input", ContextMinTokens: 0, AmountNanos: 7}}
	if got := billing.ResolveRate(base, rates, "input", "", -10); got != 7 {
		t.Fatalf("negative prompt = %d, want 7", got)
	}
}

func TestCostNanos_PrecisionAndSaturation(t *testing.T) {
	base := billing.BasePrice{}
	rates := []billing.Rate{{Component: "output", ContextMinTokens: 0, AmountNanos: 75_000_000}}
	got := billing.CostNanos(billing.Tokens{Output: 1}, base, rates, "")
	if got != 75 {
		t.Fatalf("1 token at 0.075/M = %d nanos, want 75", got)
	}
	big := billing.BasePrice{Output: math.MaxInt64}
	if got := billing.CostNanos(billing.Tokens{Output: math.MaxInt64}, big, nil, ""); got != math.MaxInt64 {
		t.Fatalf("overflow = %d, want MaxInt64", got)
	}
	// 恰好落在溢出边界：1_000_000 × MaxInt64 / 1e6 = MaxInt64，不 panic。
	if got := billing.CostNanos(billing.Tokens{Output: 1_000_000}, big, nil, ""); got != math.MaxInt64 {
		t.Fatalf("exact boundary = %d, want MaxInt64", got)
	}
	// 乘积 1e9 × 1e12 = 1e21 超过 64 位，但商 1e21 / 1e6 = 1e15 仍可表示。
	wideRates := []billing.Rate{{Component: "output", ContextMinTokens: 0, AmountNanos: 1_000_000_000_000}}
	if got := billing.CostNanos(billing.Tokens{Output: 1_000_000_000}, base, wideRates, ""); got != 1_000_000_000_000_000 {
		t.Fatalf("product >64bit but quotient representable = %d, want 1000000000000000", got)
	}
	// 两项乘积各为 2×2^62 = 2^63，低位相加进位到高位：总和 2^64，商 2^64 / 1e6 = 18446744073709。
	carryBase := billing.BasePrice{Input: 1 << 62, Output: 1 << 62}
	if got := billing.CostNanos(billing.Tokens{Input: 2, Output: 2}, carryBase, nil, ""); got != 18_446_744_073_709 {
		t.Fatalf("multi-term carry across 64-bit halves = %d, want 18446744073709", got)
	}
}

func TestCostNanos_FourComponentsBaseAndNegativeGuard(t *testing.T) {
	base := billing.BasePrice{
		Input:      1_000_000,
		Output:     4_000_000,
		CacheRead:  100_000,
		CacheWrite: 500_000,
	}
	tok := billing.Tokens{Input: 1000, CacheRead: 2000, CacheWrite: 3000, Output: 4000}
	// (1000×1e6 + 2000×1e5 + 3000×5e5 + 4000×4e6) / 1e6 = 18700
	if got := billing.CostNanos(tok, base, nil, ""); got != 18700 {
		t.Fatalf("four components = %d, want 18700", got)
	}
	if got := billing.CostNanos(billing.Tokens{Input: -1, Output: 1000}, base, nil, ""); got != 0 {
		t.Fatalf("negative token guard = %d, want 0", got)
	}
}

func TestFromReportedCost_NanosAndGuards(t *testing.T) {
	if got := billing.FromReportedCost(0.075); got != 75_000_000 {
		t.Fatalf("reported nanos = %d", got)
	}
	if got := billing.FromReportedCost(math.NaN()); got != 0 {
		t.Fatalf("NaN = %d, want 0", got)
	}
	if got := billing.FromReportedCost(math.Inf(1)); got != 0 {
		t.Fatalf("Inf = %d, want 0", got)
	}
	if got := billing.FromReportedCost(-1); got != 0 {
		t.Fatalf("negative = %d, want 0", got)
	}
	if got := billing.FromReportedCost(math.MaxFloat64); got != math.MaxInt64 {
		t.Fatalf("MaxFloat64 = %d, want MaxInt64", got)
	}
}
