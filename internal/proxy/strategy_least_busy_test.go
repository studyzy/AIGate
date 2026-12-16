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

// 本文件用同包白盒测试钉住 least-busy 策略与公共上游限额过滤 helper：
// 过滤口径（RPM/TPM 超限剔除、Limit=0 不限、全超限返回空）、最小 inflight 选择、
// 并列随机、单候选短路、全部超限错误、空配置校验与 RuntimeAware 标记。

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"aigate/internal/model"
)

func leastBusyCandidates(ids ...uint) []model.Candidate {
	out := make([]model.Candidate, 0, len(ids))
	for _, id := range ids {
		out = append(out, model.Candidate{ProviderModelID: id})
	}
	return out
}

// filterByUpstreamLimits 的口径与限流层一致：RPM 用量 +1、TPM 用量 +估算输入，
// 超过候选项限额才剔除；Limit=0 表示不限；全部超限返回空切片。
func TestFilterByUpstreamLimits(t *testing.T) {
	t.Run("removes candidates over RPM or TPM limits", func(t *testing.T) {
		candidates := []model.Candidate{
			{ProviderModelID: 1, RPMLimit: 5},
			{ProviderModelID: 2, TPMLimit: 10},
			{ProviderModelID: 3},
			{ProviderModelID: 4, RPMLimit: 5, TPMLimit: 20},
		}
		runtime := map[uint]CandidateRuntime{
			1: {RPM: 5},                     // 5+1 > 5：RPM 超限
			2: {TPM: 10},                    // 10+1 > 10：TPM 超限
			3: {RPM: 1 << 30, TPM: 1 << 40}, // Limit=0 不限
			4: {RPM: 4, TPM: 19},            // 4+1=5、19+1=20：恰在限额内，保留
		}
		got := filterByUpstreamLimits(candidates, runtime, 1)
		if ids := candidateIDs(got); !reflect.DeepEqual(ids, []uint{3, 4}) {
			t.Fatalf("filterByUpstreamLimits = %v, want [3 4]", ids)
		}
	})

	t.Run("estimated input tokens scale the TPM check", func(t *testing.T) {
		candidates := []model.Candidate{{ProviderModelID: 1, TPMLimit: 10}}
		atLimit := map[uint]CandidateRuntime{1: {TPM: 5}}
		// 5+5=10 不超限（边界保留）。
		if got := filterByUpstreamLimits(candidates, atLimit, 5); len(got) != 1 {
			t.Fatalf("at TPM limit = %v, want candidate kept", candidateIDs(got))
		}
		// 5+6=11 > 10 超限。
		if got := filterByUpstreamLimits(candidates, atLimit, 6); len(got) != 0 {
			t.Fatalf("over TPM limit = %v, want candidate removed", candidateIDs(got))
		}
	})

	t.Run("zero limits mean unlimited", func(t *testing.T) {
		candidates := []model.Candidate{{ProviderModelID: 1}, {ProviderModelID: 2}}
		runtime := map[uint]CandidateRuntime{
			1: {RPM: 1 << 30, TPM: 1 << 40},
			2: {RPM: 1 << 40, TPM: 1 << 50},
		}
		got := filterByUpstreamLimits(candidates, runtime, 100)
		if ids := candidateIDs(got); !reflect.DeepEqual(ids, []uint{1, 2}) {
			t.Fatalf("filterByUpstreamLimits with zero limits = %v, want [1 2]", ids)
		}
	})

	t.Run("all over limit returns empty", func(t *testing.T) {
		candidates := []model.Candidate{
			{ProviderModelID: 1, RPMLimit: 1},
			{ProviderModelID: 2, TPMLimit: 10},
		}
		got := filterByUpstreamLimits(candidates, map[uint]CandidateRuntime{
			1: {RPM: 1},
			2: {TPM: 10},
		}, 1)
		if len(got) != 0 {
			t.Fatalf("filterByUpstreamLimits all over limit = %v, want empty", candidateIDs(got))
		}
	})

	t.Run("nil runtime map relies on zero usage", func(t *testing.T) {
		candidates := []model.Candidate{{ProviderModelID: 1, RPMLimit: 1, TPMLimit: 1}}
		if got := filterByUpstreamLimits(candidates, nil, 1); len(got) != 1 {
			t.Fatalf("filterByUpstreamLimits(nil runtime) = %v, want all candidates kept", candidateIDs(got))
		}
	})
}

func TestLeastBusySelect(t *testing.T) {
	s := leastBusyStrategy{}

	t.Run("picks the candidate with the fewest inflight requests", func(t *testing.T) {
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: leastBusyCandidates(1, 2, 3),
			Runtime: map[uint]CandidateRuntime{
				1: {Inflight: 7},
				2: {Inflight: 2},
				3: {Inflight: 5},
			},
			RandIntn: func(int) int {
				t.Fatal("RandIntn must not be called when the minimum is unique")
				return 0
			},
		}, StrategyDeps{})
		if err != nil {
			t.Fatalf("Select: %v", err)
		}
		if res.ProviderModelID != 2 || res.Cause != "least_busy" {
			t.Fatalf("result = %+v, want id=2 cause=least_busy", res)
		}
		if got, ok := res.Detail["inflight"]; !ok || got != 2 {
			t.Fatalf("detail inflight = %v, want 2", res.Detail)
		}
	})

	t.Run("ties are broken randomly among the minimum", func(t *testing.T) {
		runtime := map[uint]CandidateRuntime{
			1: {Inflight: 3},
			2: {Inflight: 1},
			3: {Inflight: 1},
		}
		// 并列候选按候选顺序收集：[2, 3]；pick 0 → 2、pick 1 → 3。
		for pick, wantID := range []uint{2, 3} {
			res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
				Candidates: leastBusyCandidates(1, 2, 3),
				Runtime:    runtime,
				RandIntn: func(n int) int {
					if n != 2 {
						t.Fatalf("randIntn n = %d, want 2 tied candidates", n)
					}
					return int(pick)
				},
			}, StrategyDeps{})
			if err != nil || res.ProviderModelID != wantID || res.Cause != "least_busy" {
				t.Fatalf("pick=%d: result=%+v err=%v, want id=%d cause=least_busy", pick, res, err, wantID)
			}
			if got := res.Detail["inflight"]; got != 1 {
				t.Fatalf("pick=%d: detail inflight = %v, want 1", pick, got)
			}
		}
	})

	t.Run("missing runtime entries count as zero inflight", func(t *testing.T) {
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: leastBusyCandidates(1, 2),
			Runtime:    map[uint]CandidateRuntime{1: {Inflight: 1}},
		}, StrategyDeps{})
		if err != nil || res.ProviderModelID != 2 || res.Cause != "least_busy" {
			t.Fatalf("result=%+v err=%v, want id=2 cause=least_busy", res, err)
		}
		if got := res.Detail["inflight"]; got != 0 {
			t.Fatalf("detail inflight = %v, want 0", got)
		}
	})

	t.Run("single candidate short circuits", func(t *testing.T) {
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: leastBusyCandidates(5),
			RandIntn: func(int) int {
				t.Fatal("RandIntn must not be called for a single candidate")
				return 0
			},
		}, StrategyDeps{})
		if err != nil || res.ProviderModelID != 5 || res.Cause != "single_candidate" {
			t.Fatalf("result=%+v err=%v, want id=5 cause=single_candidate", res, err)
		}
		if res.Detail != nil {
			t.Fatalf("detail = %+v, want nil for a single candidate", res.Detail)
		}
	})

	t.Run("filters over-limit candidates before picking the minimum", func(t *testing.T) {
		in := RouteInput{
			Candidates: []model.Candidate{
				{ProviderModelID: 1, RPMLimit: 5},
				{ProviderModelID: 2, TPMLimit: 10},
				{ProviderModelID: 3},
			},
			Request: RequestShape{EstimatedInputTokens: 5},
			Runtime: map[uint]CandidateRuntime{
				1: {Inflight: 0, RPM: 5}, // 最闲但 RPM 5+1>5，必须剔除
				2: {Inflight: 1, TPM: 5}, // TPM 5+5=10 恰在限额内，保留
				3: {Inflight: 4},         // 保留
			},
			RandIntn: func(int) int {
				t.Fatal("RandIntn must not be called when the minimum is unique")
				return 0
			},
		}
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 2 || res.Cause != "least_busy" {
			t.Fatalf("result=%+v err=%v, want id=2 cause=least_busy", res, err)
		}
		if got := res.Detail["inflight"]; got != 1 {
			t.Fatalf("detail inflight = %v, want 1", got)
		}

		// 估算输入升到 6：TPM 5+6=11>10，候选 2 也被剔除，只剩候选 3。
		in.Request.EstimatedInputTokens = 6
		in.Runtime = map[uint]CandidateRuntime{
			1: {Inflight: 0, RPM: 5},
			2: {Inflight: 1, TPM: 5},
			3: {Inflight: 4},
		}
		in.RandIntn = nil
		res, err = s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 3 || res.Cause != "single_candidate" {
			t.Fatalf("result=%+v err=%v, want id=3 cause=single_candidate", res, err)
		}
	})

	t.Run("all candidates over limit returns errNoCandidateWithinLimits", func(t *testing.T) {
		in := RouteInput{
			Candidates: []model.Candidate{
				{ProviderModelID: 1, RPMLimit: 1},
				{ProviderModelID: 2, TPMLimit: 10},
			},
			Request: RequestShape{EstimatedInputTokens: 10},
			Runtime: map[uint]CandidateRuntime{
				1: {RPM: 1},
				2: {TPM: 10},
			},
			RandIntn: func(int) int {
				t.Fatal("RandIntn must not be called when every candidate is over limit")
				return 0
			},
		}
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if !errors.Is(err, errNoCandidateWithinLimits) {
			t.Fatalf("err = %v, want errNoCandidateWithinLimits (result=%+v)", err, res)
		}
	})

	t.Run("empty candidate set returns errNoCandidateWithinLimits", func(t *testing.T) {
		_, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{}, StrategyDeps{})
		if !errors.Is(err, errNoCandidateWithinLimits) {
			t.Fatalf("err = %v, want errNoCandidateWithinLimits", err)
		}
	})

	// 冷却过滤在 selectCandidate 统一完成：策略本身不重复剔除冷却候选。
	t.Run("cooldown filtering is left to selectCandidate", func(t *testing.T) {
		in := RouteInput{
			ServiceModel: &model.ServiceModel{ID: 7},
			Candidates:   leastBusyCandidates(1, 2, 3),
			Runtime: map[uint]CandidateRuntime{
				1: {Inflight: 0, Cooldown: true},
				2: {Inflight: 5},
				3: {Inflight: 9},
			},
		}
		direct, err := s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || direct.ProviderModelID != 1 || direct.Cause != "least_busy" {
			t.Fatalf("direct Select result=%+v err=%v, want id=1 (strategy must not filter cooldown)", direct, err)
		}
		chosen, res := selectCandidate(context.Background(), s, json.RawMessage(`{}`), in, StrategyDeps{})
		if chosen.ProviderModelID != 2 || res.ProviderModelID != 2 || res.Cause != "least_busy" {
			t.Fatalf("selectCandidate chosen=%+v result=%+v, want id=2 cause=least_busy", chosen, res)
		}
		if got := res.Detail["inflight"]; got != 5 {
			t.Fatalf("detail inflight = %v, want 5", got)
		}
	})
}

func TestLeastBusyValidateConfig(t *testing.T) {
	s := leastBusyStrategy{}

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

	t.Run("rejects unknown fields and malformed configs", func(t *testing.T) {
		got, err := s.ValidateConfig(context.Background(), `{"unknown":1}`)
		if err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Fatalf("ValidateConfig(unknown field) = %s, err=%v; want unknown field error", got, err)
		}
		cases := []struct {
			name string
			raw  string
		}{
			{"unexpected strategy field", `{"weights":{"1":1}}`},
			{"not json", "{not json"},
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

func TestLeastBusyDescribe(t *testing.T) {
	d := leastBusyStrategy{}.Describe()
	if d.Name != "least-busy" || d.Title != "Least busy" {
		t.Fatalf("descriptor = %+v, want name=least-busy title=Least busy", d)
	}
	if len(d.Fields) != 0 {
		t.Fatalf("fields = %+v, want none (least-busy has no configuration)", d.Fields)
	}
}

func TestLeastBusyIsRuntimeAware(t *testing.T) {
	if !strategyUsesRuntime(leastBusyStrategy{}) {
		t.Fatal("least-busy must be runtime-aware: it needs inflight and RPM/TPM")
	}
	s, err := StrategyByName("least-busy")
	if err != nil {
		t.Fatalf("least-busy is not registered: %v", err)
	}
	if !strategyUsesRuntime(s) {
		t.Fatal("registered least-busy must be runtime-aware")
	}
}
