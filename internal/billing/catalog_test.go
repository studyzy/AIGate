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
	"time"

	"aigate/internal/billing"
)

func TestSelectPrice_PicksLatestEffective(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	prices := []billing.DatedPrice{
		{ID: 1, EffectiveAt: t0, Base: billing.BasePrice{Output: 1}},
		{ID: 2, EffectiveAt: t1, Base: billing.BasePrice{Output: 2}},
	}
	if got, ok := billing.SelectPrice(prices, t1.Add(-time.Second)); !ok || got.ID != 1 || got.Base.Output != 1 {
		t.Fatalf("before t1 = %+v ok=%v", got, ok)
	}
	if got, ok := billing.SelectPrice(prices, t1); !ok || got.ID != 2 || got.Base.Output != 2 {
		t.Fatalf("at t1 = %+v ok=%v", got, ok)
	}
	if _, ok := billing.SelectPrice(nil, time.Now()); ok {
		t.Fatal("empty catalog must not match")
	}
	future := []billing.DatedPrice{{EffectiveAt: time.Now().Add(time.Hour)}}
	if _, ok := billing.SelectPrice(future, time.Now()); ok {
		t.Fatal("future-only catalog must not match")
	}
}

func TestSelectPrice_SortsUnorderedInput(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	prices := []billing.DatedPrice{
		{ID: 2, EffectiveAt: t1, Base: billing.BasePrice{Output: 2}},
		{ID: 1, EffectiveAt: t0, Base: billing.BasePrice{Output: 1}},
	}
	if got, _ := billing.SelectPrice(prices, t1); got.ID != 2 || got.Base.Output != 2 {
		t.Fatalf("unordered input = %+v", got)
	}
}

func TestConvertNanos_ForwardRate(t *testing.T) {
	// 1 USD = 7.1 CNY；100 USD = 100e9 纳元 → 710e9 纳元
	if got := billing.ConvertNanos(100*billing.NanosPerUnit, 7_100_000); got != 710*billing.NanosPerUnit {
		t.Fatalf("convert = %d", got)
	}
}

func TestConvertNanos_Identity(t *testing.T) {
	if got := billing.ConvertNanos(12345, billing.SameCurrencyRate); got != 12345 {
		t.Fatalf("identity = %d", got)
	}
}

// 溢出边界：折算结果超出 int64 才饱和到 MaxInt64；中间乘积超 64 位但结果可表示时必须正常返回。
func TestConvertNanos_SaturatesOnlyOnTrueOverflow(t *testing.T) {
	if got := billing.ConvertNanos(math.MaxInt64, billing.NanosPerUnit); got != math.MaxInt64 {
		t.Fatalf("overflow = %d, want MaxInt64", got)
	}
	// 乘积 1e21 超过 int64，但折算结果 1e12 × 1e9 / 1e6 = 1e15 可表示。
	if got := billing.ConvertNanos(1_000_000_000_000, 1_000_000_000); got != 1_000_000_000_000_000 {
		t.Fatalf("wide product = %d, want 1000000000000000", got)
	}
}

func TestSelectRate_LatestEffective(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	rates := []billing.DatedRate{
		{EffectiveAt: base, RateMicros: 7_000_000},
		{EffectiveAt: base.Add(time.Hour), RateMicros: 7_100_000},
	}
	if got, ok := billing.SelectRate(rates, base.Add(30*time.Minute)); !ok || got != 7_000_000 {
		t.Fatalf("rate = %d ok=%v", got, ok)
	}
	if _, ok := billing.SelectRate(nil, base); ok {
		t.Fatal("empty rates must not match")
	}
}
