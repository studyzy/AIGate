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
	"testing"
	"time"
)

var comparableAt = time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)

// 比价标量必须把输入与输出都算进去：只便宜在输入上、输出极贵的模型不应排在最前。
func TestComparablePrice_WeighsBothDirections(t *testing.T) {
	cheapInput := []DatedPrice{{EffectiveAt: comparableAt.Add(-time.Hour), Base: BasePrice{Input: 1_000, Output: 1_000_000}}}
	balanced := []DatedPrice{{EffectiveAt: comparableAt.Add(-time.Hour), Base: BasePrice{Input: 100_000, Output: 100_000}}}

	a, okA := ComparablePrice(cheapInput, comparableAt)
	b, okB := ComparablePrice(balanced, comparableAt)
	if !okA || !okB {
		t.Fatal("both prices should resolve")
	}
	// 合成量 1000/1000：(1000×1_000 + 1000×1_000_000)/1e6 = 1001；后者 = 200
	if a <= b {
		t.Fatalf("input-only cheap model scored %d, balanced scored %d; output must weigh in", a, b)
	}
}

// 比价固定按 period="" 计价：只认基础价与 period=""、档位 ≤1000 的通配费率行。
func TestComparablePrice_IgnoresPeakAndHighContextTiers(t *testing.T) {
	prices := []DatedPrice{{
		EffectiveAt: comparableAt.Add(-time.Hour),
		Base:        BasePrice{Input: 500_000, Output: 500_000},
		Rates: []Rate{
			{Component: ComponentInput, Period: "", ContextMinTokens: 0, AmountNanos: 100_000},
			{Component: ComponentOutput, Period: "", ContextMinTokens: 0, AmountNanos: 100_000},
			{Component: ComponentInput, Period: "peak", ContextMinTokens: 0, AmountNanos: 99_000_000},
			{Component: ComponentOutput, Period: "offpeak", ContextMinTokens: 0, AmountNanos: 99_000_000},
			{Component: ComponentInput, Period: "", ContextMinTokens: 1001, AmountNanos: 99_000_000},
			{Component: ComponentOutput, Period: "", ContextMinTokens: 1001, AmountNanos: 99_000_000},
		},
	}}
	got, ok := ComparablePrice(prices, comparableAt)
	if !ok {
		t.Fatal("price should resolve")
	}
	// (1000×100_000 + 1000×100_000) / 1e6 = 200
	if got != 200 {
		t.Fatalf("comparable = %d, want 200 from wildcard tier 0 only", got)
	}
}

// 无匹配费率行时回落到基础价。
func TestComparablePrice_BaseFallback(t *testing.T) {
	prices := []DatedPrice{{EffectiveAt: comparableAt.Add(-time.Hour), Base: BasePrice{Input: 500_000, Output: 500_000}}}
	got, ok := ComparablePrice(prices, comparableAt)
	if !ok || got != 1_000 {
		t.Fatalf("base fallback = %d ok=%v, want 1000", got, ok)
	}
}

// 无价目、或全部价目晚于 at：ok=false，调用方据此把候选排到已定价候选之后。
func TestComparablePrice_MissingPrice(t *testing.T) {
	if _, ok := ComparablePrice(nil, comparableAt); ok {
		t.Fatal("empty price list should not resolve")
	}
	future := []DatedPrice{{EffectiveAt: comparableAt.Add(time.Hour), Base: BasePrice{Input: 1, Output: 1}}}
	if _, ok := ComparablePrice(future, comparableAt); ok {
		t.Fatal("prices effective only in the future should not resolve")
	}
}

// 只取 at 时刻生效的最新快照，旧价目不参与。
func TestComparablePrice_UsesLatestEffective(t *testing.T) {
	prices := []DatedPrice{
		{EffectiveAt: comparableAt.Add(-2 * time.Hour), Base: BasePrice{Input: 1_000, Output: 1_000}},
		{EffectiveAt: comparableAt.Add(-time.Hour), Base: BasePrice{Input: 100_000, Output: 100_000}},
	}
	got, ok := ComparablePrice(prices, comparableAt)
	if !ok {
		t.Fatal("price should resolve")
	}
	want, _ := ComparablePrice([]DatedPrice{prices[1]}, comparableAt)
	if got != want || got != 200 {
		t.Fatalf("got %d, want %d (latest snapshot, 200)", got, want)
	}
}
