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

// 本文件是 billing 包的黑盒测试夹具与计价引擎用例。
// fakeSource 以内存数据实现 Source 接口，使引擎用例不触达数据库与时钟。

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeSource struct {
	model    ModelInfo
	prices   []DatedPrice
	rate     []DatedRate
	cal      Calendar
	platform string
	err      error
}

func (f fakeSource) Model(context.Context, uint) (ModelInfo, error)            { return f.model, f.err }
func (f fakeSource) Prices(context.Context, uint) ([]DatedPrice, error)        { return f.prices, f.err }
func (f fakeSource) Rate(context.Context, string, string) ([]DatedRate, error) { return f.rate, f.err }
func (f fakeSource) Calendar(context.Context, time.Time, time.Time) (Calendar, error) {
	if f.cal == nil {
		return NewCalendar(nil), nil
	}
	return f.cal, nil
}
func (f fakeSource) PlatformCurrency(context.Context) (string, error) { return f.platform, nil }

var _ Source = fakeSource{}

func ptr(f float64) *float64 { return &f }

// offpeakAt 是确定性的空闲时刻：2026-11-21 周六 03:00 UTC。
// 用例一律使用固定时刻，不依赖 time.Now()，避免随执行时刻变档导致偶发失败。
var offpeakAt = time.Date(2026, 11, 21, 3, 0, 0, 0, time.UTC)

func TestEngine_OffpeakScheduleSelectsOffpeakColumns(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	at := time.Date(2026, 11, 23, 10, 0, 0, 0, loc) // 周一 10:00 → 高峰
	sched, _ := ParsePeakSchedule(`{"timezone":"Asia/Shanghai","windows":[{"days":[1,2,3,4,5],"start":"09:00","end":"12:00"}]}`)
	src := fakeSource{
		model: ModelInfo{Currency: "CNY", EnablePeak: true, UseUpstreamCost: false},
		prices: []DatedPrice{{ID: 1, EffectiveAt: at.Add(-24 * time.Hour), Currency: "CNY", Schedule: sched,
			Base:  BasePrice{Output: 4_000_000},
			Rates: []Rate{{Component: ComponentOutput, Period: "peak", ContextMinTokens: 0, AmountNanos: 8_000_000}}}},
		platform: "CNY",
	}
	r, err := NewEngine(src, loc).Compute(context.Background(), 1, Input{At: at, Tokens: Tokens{Output: 1_000_000}})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Peak || r.PricingPeriod != "peak" || r.PriceID != 1 || r.VendorNanos != 8_000_000 || r.FromUpstream {
		t.Fatalf("peak result = %+v", r)
	}
	if r.FXRateMicros != SameCurrencyRate || r.PlatformNanos != r.VendorNanos {
		t.Fatalf("same-currency fx = %+v", r)
	}
}

func TestEngine_UpstreamReportedCostWins(t *testing.T) {
	loc := time.UTC
	at := offpeakAt
	src := fakeSource{
		model: ModelInfo{Currency: "CNY", UseUpstreamCost: true},
		prices: []DatedPrice{{ID: 5, EffectiveAt: at.Add(-time.Hour), Currency: "CNY",
			Base: BasePrice{Output: 99_000_000}}},
		platform: "CNY",
	}
	r, err := NewEngine(src, loc).Compute(context.Background(), 1,
		Input{At: at, Tokens: Tokens{Output: 1_000_000}, ReportedCost: ptr(0.00176)})
	if err != nil {
		t.Fatal(err)
	}
	if !r.FromUpstream || r.VendorNanos != 1_760_000 {
		t.Fatalf("upstream result = %+v, want 1760000 from upstream", r)
	}
	if r.PriceID != 5 || r.PricingPeriod != "" {
		t.Fatalf("upstream metadata = %+v, want price 5 and empty period", r)
	}
	if r.FXRateMicros != SameCurrencyRate || r.PlatformNanos != 1_760_000 {
		t.Fatalf("upstream same-currency fx = %+v", r)
	}
}

func TestEngine_UpstreamIgnoredWhenDisabled(t *testing.T) {
	loc := time.UTC
	at := offpeakAt // 周六
	// 仅工作日 09:00–12:00 为高峰：周六落在窗口 days 之外 → 可评估且非高峰。
	sched, _ := ParsePeakSchedule(`{"timezone":"UTC","windows":[{"days":[1,2,3,4,5],"start":"09:00","end":"12:00"}]}`)
	src := fakeSource{
		model: ModelInfo{Currency: "CNY", EnablePeak: true, UseUpstreamCost: false},
		prices: []DatedPrice{{ID: 1, EffectiveAt: at.Add(-time.Hour), Currency: "CNY", Schedule: sched,
			Base: BasePrice{Output: 4_000_000}}},
		platform: "CNY",
	}
	r, err := NewEngine(src, loc).Compute(context.Background(), 1,
		Input{At: at, Tokens: Tokens{Output: 1_000_000}, ReportedCost: ptr(9.99)})
	if err != nil {
		t.Fatal(err)
	}
	if r.FromUpstream || r.VendorNanos != 4_000_000 || r.PricingPeriod != "offpeak" || r.Peak {
		t.Fatalf("result = %+v, want base 4000000 at offpeak", r)
	}
	if r.PriceID != 1 || r.FXRateMicros != SameCurrencyRate {
		t.Fatalf("metadata = %+v", r)
	}
}

// 时区非法 → fail-closed 取高峰价
func TestEngine_UnevaluableScheduleBillsPeak(t *testing.T) {
	loc := time.UTC
	at := offpeakAt
	sched, _ := ParsePeakSchedule(`{"timezone":"Not/AZone","windows":[{"days":[1],"start":"09:00","end":"12:00"}]}`)
	src := fakeSource{
		model: ModelInfo{Currency: "CNY", EnablePeak: true},
		prices: []DatedPrice{{ID: 1, EffectiveAt: at.Add(-time.Hour), Currency: "CNY", Schedule: sched,
			Base:  BasePrice{Output: 4_000_000},
			Rates: []Rate{{Component: ComponentOutput, Period: "peak", ContextMinTokens: 0, AmountNanos: 8_000_000}}}},
		platform: "CNY",
	}
	r, err := NewEngine(src, loc).Compute(context.Background(), 1, Input{At: at, Tokens: Tokens{Output: 1_000_000}})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Peak || r.PricingPeriod != "peak" || r.VendorNanos != 8_000_000 {
		t.Fatalf("unevaluable must bill peak: %+v", r)
	}
}

// enable_peak_pricing=false 从不高价计价：即使价目行带着无法评估的时段。
func TestEngine_PeakDisabledNeverBillsPeak(t *testing.T) {
	loc := time.UTC
	at := time.Date(2026, 11, 23, 10, 0, 0, 0, loc) // 周一 10:00，若启用峰谷则为高峰
	sched, _ := ParsePeakSchedule(`{"timezone":"Not/AZone","windows":[{"days":[1],"start":"09:00","end":"12:00"}]}`)
	src := fakeSource{
		model: ModelInfo{Currency: "CNY", EnablePeak: false},
		prices: []DatedPrice{{ID: 1, EffectiveAt: at.Add(-time.Hour), Currency: "CNY", Schedule: sched,
			Base:  BasePrice{Output: 4_000_000},
			Rates: []Rate{{Component: ComponentOutput, Period: "peak", ContextMinTokens: 0, AmountNanos: 8_000_000}}}},
		platform: "CNY",
	}
	r, err := NewEngine(src, loc).Compute(context.Background(), 1, Input{At: at, Tokens: Tokens{Output: 1_000_000}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Peak || r.PricingPeriod != "" || r.VendorNanos != 4_000_000 {
		t.Fatalf("peak-disabled must bill base: %+v", r)
	}
}

func TestEngine_RateRowsResolveByPeriodAndContextTier(t *testing.T) {
	loc := time.UTC
	at := time.Date(2026, 11, 23, 10, 0, 0, 0, loc) // 周一 10:00 → 高峰
	sched, _ := ParsePeakSchedule(`{"timezone":"UTC","windows":[{"days":[1],"start":"09:00","end":"12:00"}]}`)
	prices := []DatedPrice{{
		ID: 7, EffectiveAt: at.Add(-time.Hour), Currency: "CNY", Schedule: sched,
		Base: BasePrice{Input: 1_000_000},
		Rates: []Rate{
			{Component: ComponentInput, Period: "", ContextMinTokens: 0, AmountNanos: 1_000_000},
			{Component: ComponentInput, Period: "peak", ContextMinTokens: 0, AmountNanos: 2_000_000},
			{Component: ComponentInput, Period: "peak", ContextMinTokens: 128_000, AmountNanos: 3_000_000},
		},
	}}
	src := fakeSource{
		model:    ModelInfo{Currency: "CNY", EnablePeak: true},
		prices:   prices,
		platform: "CNY",
	}
	// prompt 100k 命中 peak tier 0：100000×2e6/1e6 = 200000
	r, err := NewEngine(src, loc).Compute(context.Background(), 1, Input{At: at, Tokens: Tokens{Input: 100_000}})
	if err != nil {
		t.Fatal(err)
	}
	if r.VendorNanos != 200_000 || r.PricingPeriod != "peak" || r.PriceID != 7 {
		t.Fatalf("100k prompt = %+v, want 200000 at peak tier 0", r)
	}
	// prompt 200k 命中 peak tier 128k：200000×3e6/1e6 = 600000
	r, err = NewEngine(src, loc).Compute(context.Background(), 1, Input{At: at, Tokens: Tokens{Input: 200_000}})
	if err != nil {
		t.Fatal(err)
	}
	if r.VendorNanos != 600_000 || r.PricingPeriod != "peak" {
		t.Fatalf("200k prompt = %+v, want 600000 at peak tier 128k", r)
	}
}

func TestEngine_CrossCurrencyUsesRate(t *testing.T) {
	at := offpeakAt
	src := fakeSource{
		model: ModelInfo{Currency: "USD", EnablePeak: false},
		prices: []DatedPrice{{ID: 1, EffectiveAt: at.Add(-time.Hour), Currency: "USD",
			Base: BasePrice{Output: 8_000_000}}},
		rate:     []DatedRate{{EffectiveAt: at.Add(-time.Hour), RateMicros: 7_100_000}},
		platform: "CNY",
	}
	r, err := NewEngine(src, time.UTC).Compute(context.Background(), 1, Input{At: at, Tokens: Tokens{Output: 1_000_000}})
	if err != nil {
		t.Fatal(err)
	}
	// 8 USD = 8_000_000 纳元 → ×7.1 = 56_800_000 纳元 CNY
	if r.VendorNanos != 8_000_000 || r.PlatformNanos != 56_800_000 || r.PlatformCurrency != "CNY" {
		t.Fatalf("result = %+v", r)
	}
	if r.FXRateMicros != 7_100_000 || r.PricingPeriod != "" || r.PriceID != 1 {
		t.Fatalf("metadata = %+v", r)
	}
}

func TestEngine_NoPriceIsError(t *testing.T) {
	src := fakeSource{model: ModelInfo{Currency: "CNY"}, platform: "CNY"}
	if _, err := NewEngine(src, time.UTC).Compute(context.Background(), 1, Input{At: offpeakAt, Tokens: Tokens{Output: 1}}); err == nil {
		t.Fatal("missing price must return error so caller stores zero and warns")
	}
}

func TestEngine_MissingRateStillReturnsVendorAmount(t *testing.T) {
	at := offpeakAt
	src := fakeSource{
		model: ModelInfo{Currency: "USD", EnablePeak: false},
		prices: []DatedPrice{{ID: 1, EffectiveAt: at.Add(-time.Hour), Currency: "USD",
			Base: BasePrice{Output: 8_000_000}}},
		platform: "CNY",
	}
	r, err := NewEngine(src, time.UTC).Compute(context.Background(), 1, Input{At: at, Tokens: Tokens{Output: 1_000_000}})
	if err == nil {
		t.Fatal("missing rate must surface as error")
	}
	if !errors.Is(err, ErrMissingRate) {
		t.Fatalf("err = %v, want ErrMissingRate", err)
	}
	if r.VendorNanos != 8_000_000 || r.PlatformNanos != 0 || r.FXRateMicros != 0 {
		t.Fatalf("vendor amount must survive and fx rate stay 0: %+v", r)
	}
}

// TestEngine_ModelCurrencyEmptyUsesPriceSnapshotCurrency 钉住线上真实出现过的缺陷：
// 模型没配币种（= 不参与金额记账的意图），但价目快照自己带了币种。
// 此时金额币种必须取快照币种，否则跨币种折算会退化成 "->CNY" 的非法币种对，
// 解析出来的模型金额照常记账，平台金额却恒为 0。
func TestEngine_ModelCurrencyEmptyUsesPriceSnapshotCurrency(t *testing.T) {
	at := offpeakAt
	src := fakeSource{
		model:    ModelInfo{Currency: "", UseUpstreamCost: false},
		prices:   []DatedPrice{{ID: 1, EffectiveAt: at.Add(-time.Hour), Currency: "CNY", Base: BasePrice{Output: 4_000_000}}},
		platform: "CNY",
	}
	r, err := NewEngine(src, time.UTC).Compute(context.Background(), 1, Input{At: at, Tokens: Tokens{Output: 500}})
	if err != nil {
		t.Fatalf("同币种不应需要汇率: %v", err)
	}
	if r.ModelCurrency != "CNY" {
		t.Fatalf("ModelCurrency = %q, want the snapshot currency CNY", r.ModelCurrency)
	}
	if r.VendorNanos != 2000 {
		t.Fatalf("VendorNanos = %d, want 2000", r.VendorNanos)
	}
	// 快照币种与平台币种一致：平台金额必须等于模型金额，而不是 0。
	if r.PlatformNanos != 2000 || r.FXRateMicros != SameCurrencyRate {
		t.Fatalf("PlatformNanos = %d fx=%d, want 2000 at SameCurrencyRate", r.PlatformNanos, r.FXRateMicros)
	}
}

// TestEngine_ModelCurrencyEmptyCrossCurrencyUsesSnapshot 验证跨币种时用的也是快照币种：
// 空模型币种 + 快照 USD + 平台 CNY 且有 USD->CNY 汇率，折算必须成功。
func TestEngine_ModelCurrencyEmptyCrossCurrencyUsesSnapshot(t *testing.T) {
	at := offpeakAt
	src := fakeSource{
		model:    ModelInfo{Currency: "", UseUpstreamCost: false},
		prices:   []DatedPrice{{ID: 1, EffectiveAt: at.Add(-time.Hour), Currency: "USD", Base: BasePrice{Output: 4_000_000}}},
		rate:     []DatedRate{{EffectiveAt: at.Add(-time.Hour), RateMicros: 7_200_000}},
		platform: "CNY",
	}
	r, err := NewEngine(src, time.UTC).Compute(context.Background(), 1, Input{At: at, Tokens: Tokens{Output: 500}})
	if err != nil {
		t.Fatalf("cross-currency with a snapshot currency should resolve: %v", err)
	}
	if r.ModelCurrency != "USD" || r.VendorNanos != 2000 {
		t.Fatalf("vendor side = %q/%d, want USD/2000", r.ModelCurrency, r.VendorNanos)
	}
	if r.PlatformNanos != 14_400 || r.FXRateMicros != 7_200_000 {
		t.Fatalf("PlatformNanos = %d fx=%d, want 14400 at 7.2", r.PlatformNanos, r.FXRateMicros)
	}
}
