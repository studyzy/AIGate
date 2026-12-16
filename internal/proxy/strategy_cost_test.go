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

// 本文件用同包白盒测试钉住 cost-based 策略：
// 过滤超限候选后按 billing.ComparablePrice 选最低价、无价目排在已定价之后、
// 全部无价目取输入顺序首个、同价保持输入顺序、单候选短路、全部超限错误、
// 价格源故障退化为无价目、空配置校验、RuntimeAware 标记与冷却交给 selectCandidate。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"aigate/internal/billing"
	"aigate/internal/model"
)

// costNow 是取价测试的固定当前时刻，避免依赖真实时钟。
var costNow = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// ComparablePrice 固定按 1000 输入 + 1000 输出折价：Base{Input:n, Output:n} 折合 2n/1000 纳元。
const (
	costCheap  = int64(1_000_000) // 2000 纳元
	costMid    = int64(2_000_000) // 4000 纳元
	costPricey = int64(3_000_000) // 6000 纳元
)

// staticPrices 是固定价目来源：nanos 中没有的候选视为无生效价目。
type staticPrices struct{ nanos map[uint]int64 }

func (s staticPrices) Prices(_ context.Context, id uint) ([]billing.DatedPrice, error) {
	if n, ok := s.nanos[id]; ok {
		return []billing.DatedPrice{{
			EffectiveAt: costNow.Add(-time.Hour),
			Currency:    "USD",
			Base:        billing.BasePrice{Input: n, Output: n},
		}}, nil
	}
	return nil, nil
}

// recordingPrices 记录被取价的候选 ID，用于验证超限过滤发生在取价之前。
type recordingPrices struct {
	nanos map[uint]int64
	calls []uint
}

func (p *recordingPrices) Prices(ctx context.Context, id uint) ([]billing.DatedPrice, error) {
	p.calls = append(p.calls, id)
	return staticPrices{nanos: p.nanos}.Prices(ctx, id)
}

// errorPrices 模拟价格源故障：取价失败只让候选变成无价目，不阻断路由。
type errorPrices struct{}

func (errorPrices) Prices(context.Context, uint) ([]billing.DatedPrice, error) {
	return nil, errors.New("price source unavailable")
}

func costCandidates(ids ...uint) []model.Candidate {
	out := make([]model.Candidate, 0, len(ids))
	for _, id := range ids {
		out = append(out, model.Candidate{ProviderModelID: id})
	}
	return out
}

func TestCostBasedValidateConfig(t *testing.T) {
	s := costBasedStrategy{}

	t.Run("accepts empty config and normalizes to an empty object", func(t *testing.T) {
		for _, raw := range []string{"", "{}", ` { } `} {
			got, err := s.ValidateConfig(context.Background(), raw)
			if err != nil {
				t.Fatalf("ValidateConfig(%q): %v", raw, err)
			}
			if string(got) != "{}" {
				t.Fatalf("ValidateConfig(%q) = %s, want {}", raw, got)
			}
		}
	})

	t.Run("rejects unknown fields", func(t *testing.T) {
		got, err := s.ValidateConfig(context.Background(), `{"unknown":1}`)
		if err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Fatalf("ValidateConfig(unknown field) = %s, err=%v; want unknown field error", got, err)
		}
	})

	t.Run("rejects literal null like simple-shuffle", func(t *testing.T) {
		for _, raw := range []string{"null", " null "} {
			got, err := s.ValidateConfig(context.Background(), raw)
			if err == nil || !strings.Contains(err.Error(), "JSON object") {
				t.Fatalf("ValidateConfig(%q) = %s, err=%v; want must-be-a-JSON-object error", raw, got, err)
			}
		}
	})

	t.Run("rejects malformed and non-object configs", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
		}{
			{"not json", `{not json`},
			{"top-level array", `[]`},
			{"top-level string", `"x"`},
			{"top-level number", `1`},
			{"top-level bool", `true`},
			{"trailing data", `{} {}`},
		}
		for _, tc := range cases {
			got, err := s.ValidateConfig(context.Background(), tc.raw)
			if err == nil {
				t.Fatalf("%s: ValidateConfig(%s) = %s, want error", tc.name, tc.raw, got)
			}
		}
	})
}

func TestCostBasedDescribe(t *testing.T) {
	d := costBasedStrategy{}.Describe()
	if d.Name != "cost-based" || d.Title != "Cost based" {
		t.Fatalf("descriptor = %+v, want name=cost-based title=Cost based", d)
	}
	if len(d.Fields) != 0 {
		t.Fatalf("fields = %+v, want none (cost-based has no configuration)", d.Fields)
	}
}

func TestCostBasedSelect(t *testing.T) {
	s := costBasedStrategy{}
	ctx := context.Background()
	cfg := json.RawMessage(`{}`)

	t.Run("picks the cheapest candidate by comparable price", func(t *testing.T) {
		res, err := s.Select(ctx, cfg, RouteInput{
			Candidates: costCandidates(1, 2, 3),
			Now:        costNow,
			RandIntn: func(int) int {
				t.Fatal("RandIntn must not be called: cost-based is deterministic")
				return 0
			},
		}, StrategyDeps{Prices: staticPrices{nanos: map[uint]int64{
			1: costPricey, 2: costCheap, 3: costMid,
		}}})
		if err != nil {
			t.Fatalf("Select: %v", err)
		}
		if res.ProviderModelID != 2 || res.Cause != "cost_based" {
			t.Fatalf("result = %+v, want id=2 cause=cost_based", res)
		}
		if got := res.Detail["cost_nanos"]; got != int64(2000) {
			t.Fatalf("detail cost_nanos = %v (%T), want int64(2000)", got, got)
		}
		if got := res.Detail["priced"]; got != true {
			t.Fatalf("detail priced = %v (%T), want true", got, got)
		}
	})

	t.Run("unpriced candidates rank after priced ones", func(t *testing.T) {
		res, err := s.Select(ctx, cfg, RouteInput{
			Candidates: costCandidates(1, 2),
			Now:        costNow,
		}, StrategyDeps{Prices: staticPrices{nanos: map[uint]int64{
			2: costPricey, // 只有候选 2 有价目：哪怕最贵也排在无价目的候选 1 之前
		}}})
		if err != nil || res.ProviderModelID != 2 || res.Cause != "cost_based" {
			t.Fatalf("result=%+v err=%v, want id=2 cause=cost_based", res, err)
		}
		if got := res.Detail["cost_nanos"]; got != int64(6000) {
			t.Fatalf("detail cost_nanos = %v, want int64(6000)", got)
		}
		if got := res.Detail["priced"]; got != true {
			t.Fatalf("detail priced = %v, want true", got)
		}
	})

	t.Run("all unpriced picks the first eligible in input order", func(t *testing.T) {
		res, err := s.Select(ctx, cfg, RouteInput{
			Candidates: costCandidates(3, 1, 2),
			Now:        costNow,
		}, StrategyDeps{Prices: staticPrices{nanos: map[uint]int64{}}})
		if err != nil || res.ProviderModelID != 3 || res.Cause != "cost_based" {
			t.Fatalf("result=%+v err=%v, want id=3 cause=cost_based", res, err)
		}
		if got := res.Detail["cost_nanos"]; got != int64(0) {
			t.Fatalf("detail cost_nanos = %v, want int64(0)", got)
		}
		if got := res.Detail["priced"]; got != false {
			t.Fatalf("detail priced = %v, want false", got)
		}
	})

	t.Run("equal price keeps candidate input order", func(t *testing.T) {
		res, err := s.Select(ctx, cfg, RouteInput{
			Candidates: costCandidates(5, 1, 2),
			Now:        costNow,
		}, StrategyDeps{Prices: staticPrices{nanos: map[uint]int64{
			5: costMid, 1: costMid, 2: costMid,
		}}})
		if err != nil || res.ProviderModelID != 5 || res.Cause != "cost_based" {
			t.Fatalf("result=%+v err=%v, want id=5 (first candidate in input order) cause=cost_based", res, err)
		}
		if got := res.Detail["cost_nanos"]; got != int64(4000) {
			t.Fatalf("detail cost_nanos = %v, want int64(4000)", got)
		}
		if got := res.Detail["priced"]; got != true {
			t.Fatalf("detail priced = %v, want true", got)
		}
	})

	t.Run("filters over-limit candidates before pricing", func(t *testing.T) {
		prices := &recordingPrices{nanos: map[uint]int64{
			1: costCheap, 2: costCheap, 3: costMid, 4: costPricey,
		}}
		in := RouteInput{
			Candidates: []model.Candidate{
				{ProviderModelID: 1, RPMLimit: 5},
				{ProviderModelID: 2, TPMLimit: 10},
				{ProviderModelID: 3},
				{ProviderModelID: 4, TPMLimit: 10},
			},
			Request: RequestShape{EstimatedInputTokens: 5},
			Runtime: map[uint]CandidateRuntime{
				1: {RPM: 5}, // RPM 5+1=6>5：剔除，即使最便宜也不取价
				2: {TPM: 6}, // TPM 6+5=11>10：剔除
				3: {},       // 保留：中价
				4: {TPM: 5}, // TPM 5+5=10 恰在限额内：保留，最贵
			},
			Now: costNow,
			RandIntn: func(int) int {
				t.Fatal("RandIntn must not be called: cost-based is deterministic")
				return 0
			},
		}
		res, err := s.Select(ctx, cfg, in, StrategyDeps{Prices: prices})
		if err != nil || res.ProviderModelID != 3 || res.Cause != "cost_based" {
			t.Fatalf("result=%+v err=%v, want id=3 cause=cost_based", res, err)
		}
		if got := res.Detail["cost_nanos"]; got != int64(4000) {
			t.Fatalf("detail cost_nanos = %v, want int64(4000)", got)
		}
		if got := res.Detail["priced"]; got != true {
			t.Fatalf("detail priced = %v, want true", got)
		}
		if len(prices.calls) != 2 || prices.calls[0] != 3 || prices.calls[1] != 4 {
			t.Fatalf("price lookups = %v, want [3 4] (over-limit candidates must not be priced)", prices.calls)
		}
	})

	t.Run("single candidate short circuits", func(t *testing.T) {
		prices := &recordingPrices{nanos: map[uint]int64{5: costCheap}}
		res, err := s.Select(ctx, cfg, RouteInput{
			Candidates: costCandidates(5),
			Now:        costNow,
		}, StrategyDeps{Prices: prices})
		if err != nil || res.ProviderModelID != 5 || res.Cause != "single_candidate" {
			t.Fatalf("result=%+v err=%v, want id=5 cause=single_candidate", res, err)
		}
		if res.Detail != nil {
			t.Fatalf("detail = %+v, want nil for a single candidate", res.Detail)
		}
		if len(prices.calls) != 0 {
			t.Fatalf("price lookups = %v, want none for a single candidate", prices.calls)
		}
	})

	t.Run("all candidates over limit returns errNoCandidateWithinLimits", func(t *testing.T) {
		prices := &recordingPrices{nanos: map[uint]int64{1: costCheap, 2: costCheap}}
		in := RouteInput{
			Candidates: []model.Candidate{
				{ProviderModelID: 1, RPMLimit: 1},
				{ProviderModelID: 2, TPMLimit: 10},
			},
			Request: RequestShape{EstimatedInputTokens: 5},
			Runtime: map[uint]CandidateRuntime{
				1: {RPM: 1},
				2: {TPM: 6},
			},
			Now: costNow,
		}
		res, err := s.Select(ctx, cfg, in, StrategyDeps{Prices: prices})
		if !errors.Is(err, errNoCandidateWithinLimits) {
			t.Fatalf("err = %v, want errNoCandidateWithinLimits (result=%+v)", err, res)
		}
		if len(prices.calls) != 0 {
			t.Fatalf("price lookups = %v, want none when every candidate is over limit", prices.calls)
		}
	})

	t.Run("empty candidate set returns errNoCandidateWithinLimits", func(t *testing.T) {
		_, err := s.Select(ctx, cfg, RouteInput{Now: costNow}, StrategyDeps{})
		if !errors.Is(err, errNoCandidateWithinLimits) {
			t.Fatalf("err = %v, want errNoCandidateWithinLimits", err)
		}
	})

	t.Run("price source errors leave candidates unpriced", func(t *testing.T) {
		res, err := s.Select(ctx, cfg, RouteInput{
			Candidates: costCandidates(1, 2),
			Now:        costNow,
		}, StrategyDeps{Prices: errorPrices{}})
		if err != nil || res.ProviderModelID != 1 || res.Cause != "cost_based" {
			t.Fatalf("result=%+v err=%v, want id=1 (first unpriced) cause=cost_based", res, err)
		}
		if got := res.Detail["cost_nanos"]; got != int64(0) {
			t.Fatalf("detail cost_nanos = %v, want int64(0)", got)
		}
		if got := res.Detail["priced"]; got != false {
			t.Fatalf("detail priced = %v, want false", got)
		}
	})

	// 冷却过滤在 selectCandidate 统一完成：策略本身不重复剔除冷却候选。
	t.Run("cooldown filtering is left to selectCandidate", func(t *testing.T) {
		in := RouteInput{
			ServiceModel: &model.ServiceModel{ID: 7},
			Candidates:   costCandidates(1, 2, 3),
			Runtime: map[uint]CandidateRuntime{
				1: {Cooldown: true},
				2: {},
				3: {},
			},
			Now: costNow,
		}
		deps := StrategyDeps{Prices: staticPrices{nanos: map[uint]int64{
			1: costCheap, 2: costMid, 3: costPricey,
		}}}
		direct, err := s.Select(ctx, cfg, in, deps)
		if err != nil || direct.ProviderModelID != 1 || direct.Cause != "cost_based" {
			t.Fatalf("direct Select result=%+v err=%v, want id=1 (strategy must not filter cooldown)", direct, err)
		}
		if got := direct.Detail["cost_nanos"]; got != int64(2000) {
			t.Fatalf("direct Select detail cost_nanos = %v, want int64(2000)", got)
		}
		chosen, res := selectCandidate(ctx, s, cfg, in, deps)
		if chosen.ProviderModelID != 2 || res.ProviderModelID != 2 || res.Cause != "cost_based" {
			t.Fatalf("selectCandidate chosen=%+v result=%+v, want id=2 cause=cost_based", chosen, res)
		}
		if got := res.Detail["cost_nanos"]; got != int64(4000) {
			t.Fatalf("selectCandidate detail cost_nanos = %v, want int64(4000)", got)
		}
		if got := res.Detail["priced"]; got != true {
			t.Fatalf("selectCandidate detail priced = %v, want true", got)
		}
	})
}

func TestCostBasedIsRuntimeAware(t *testing.T) {
	if !strategyUsesRuntime(costBasedStrategy{}) {
		t.Fatal("cost-based must be runtime-aware: over-limit filtering needs RPM/TPM")
	}
	s, err := StrategyByName("cost-based")
	if err != nil {
		t.Fatalf("cost-based is not registered: %v", err)
	}
	if !strategyUsesRuntime(s) {
		t.Fatal("registered cost-based must be runtime-aware")
	}
}
