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

// 本文件用同包白盒测试钉住 latency-based 策略：
// 配置校验与默认值、流式取 TTFT / 非流式取 Total、序列为空回退、无样本 0ms 预热、
// 最近 max_samples 条均值、buffer_percent 阈值内随机、单候选短路、超限过滤与兜底错误、
// 冷却由 selectCandidate 统一处理、Describe 字段与 RuntimeAware 标记。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"aigate/internal/model"
)

func latencyCandidates(ids ...uint) []model.Candidate {
	out := make([]model.Candidate, 0, len(ids))
	for _, id := range ids {
		out = append(out, model.Candidate{ProviderModelID: id})
	}
	return out
}

// latencyDetailFloat 读取 Detail 中的毫秒均值（统一为 float64）。
func latencyDetailFloat(t *testing.T, res RouteResult, key string) float64 {
	t.Helper()
	v, ok := res.Detail[key]
	if !ok {
		t.Fatalf("detail missing %q: %+v", key, res.Detail)
	}
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("detail %q = %T(%v), want float64", key, v, v)
	}
	return f
}

func TestLatencyValidateConfig(t *testing.T) {
	s := latencyStrategy{}

	t.Run("empty config normalizes to defaults", func(t *testing.T) {
		for _, raw := range []string{"", "{}", ` { } `} {
			got, err := s.ValidateConfig(context.Background(), raw)
			if err != nil {
				t.Fatalf("ValidateConfig(%q): %v", raw, err)
			}
			if string(got) != `{"max_samples":10,"buffer_percent":0}` {
				t.Fatalf("ValidateConfig(%q) = %s, want defaults", raw, got)
			}
		}
	})

	t.Run("partial config keeps given value and fills the other default", func(t *testing.T) {
		cases := []struct {
			raw  string
			want string
		}{
			{`{"max_samples":20}`, `{"max_samples":20,"buffer_percent":0}`},
			{`{"buffer_percent":25}`, `{"max_samples":10,"buffer_percent":25}`},
			{`{"max_samples":1,"buffer_percent":0}`, `{"max_samples":1,"buffer_percent":0}`},
			{`{"max_samples":50,"buffer_percent":100}`, `{"max_samples":50,"buffer_percent":100}`},
		}
		for _, tc := range cases {
			got, err := s.ValidateConfig(context.Background(), tc.raw)
			if err != nil {
				t.Fatalf("ValidateConfig(%s): %v", tc.raw, err)
			}
			if string(got) != tc.want {
				t.Fatalf("ValidateConfig(%s) = %s, want %s", tc.raw, got, tc.want)
			}
		}
	})

	t.Run("rejects unknown field", func(t *testing.T) {
		got, err := s.ValidateConfig(context.Background(), `{"x":1}`)
		if err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Fatalf("ValidateConfig({\"x\":1}) = %s, err=%v; want unknown field error", got, err)
		}
	})

	t.Run("rejects out-of-range and non-integer values", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
		}{
			{"max_samples zero", `{"max_samples":0}`},
			{"max_samples too large", `{"max_samples":51}`},
			{"max_samples negative", `{"max_samples":-1}`},
			{"buffer_percent negative", `{"buffer_percent":-1}`},
			{"buffer_percent too large", `{"buffer_percent":101}`},
			{"max_samples float", `{"max_samples":1.5}`},
			{"buffer_percent float", `{"buffer_percent":0.5}`},
			{"max_samples string", `{"max_samples":"10"}`},
			{"buffer_percent bool", `{"buffer_percent":true}`},
			{"max_samples null", `{"max_samples":null}`},
			{"buffer_percent null", `{"buffer_percent":null}`},
		}
		for _, tc := range cases {
			got, err := s.ValidateConfig(context.Background(), tc.raw)
			if err == nil {
				t.Fatalf("%s: ValidateConfig(%s) = %s, want error", tc.name, tc.raw, got)
			}
		}
	})

	t.Run("rejects malformed and non-object configs", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
		}{
			{"not json", `{not json`},
			{"top-level null", `null`},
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

func TestLatencyDescribe(t *testing.T) {
	d := latencyStrategy{}.Describe()
	if d.Name != "latency-based" || d.Title != "Latency based" {
		t.Fatalf("descriptor = %+v, want name=latency-based title=Latency based", d)
	}
	if len(d.Fields) != 2 {
		t.Fatalf("fields = %+v, want max_samples and buffer_percent", d.Fields)
	}
	fields := map[string]StrategyConfigField{}
	for _, f := range d.Fields {
		fields[f.Key] = f
	}
	ms, ok := fields["max_samples"]
	if !ok || ms.Type != "int" || ms.Default != 10 || ms.Min == nil || *ms.Min != 1 || ms.Max == nil || *ms.Max != 50 {
		t.Fatalf("max_samples field = %+v, want int default 10 min 1 max 50", ms)
	}
	bp, ok := fields["buffer_percent"]
	if !ok || bp.Type != "int" || bp.Default != 0 || bp.Min == nil || *bp.Min != 0 || bp.Max == nil || *bp.Max != 100 {
		t.Fatalf("buffer_percent field = %+v, want int default 0 min 0 max 100", bp)
	}
}

func TestLatencySelect(t *testing.T) {
	s := latencyStrategy{}

	t.Run("streaming uses the TTFT series", func(t *testing.T) {
		res, err := s.Select(context.Background(), json.RawMessage(`{"max_samples":2,"buffer_percent":0}`), RouteInput{
			Candidates: latencyCandidates(1, 2),
			Request:    RequestShape{Streaming: true},
			Runtime: map[uint]CandidateRuntime{
				1: {TTFT: []int64{100, 200, 300}, Total: []int64{900, 900}}, // 最近 2 条均值 250
				2: {TTFT: []int64{500, 500}, Total: []int64{1, 1}},
			},
			RandIntn: func(int) int {
				t.Fatal("RandIntn must not be called when only one candidate is within buffer")
				return 0
			},
		}, StrategyDeps{})
		if err != nil {
			t.Fatalf("Select: %v", err)
		}
		if res.ProviderModelID != 1 || res.Cause != "latency_based" {
			t.Fatalf("result = %+v, want id=1 cause=latency_based", res)
		}
		if got := latencyDetailFloat(t, res, "avg_latency_ms"); got != 250 {
			t.Fatalf("avg_latency_ms = %v, want 250", got)
		}
		if got := latencyDetailFloat(t, res, "lowest_latency_ms"); got != 250 {
			t.Fatalf("lowest_latency_ms = %v, want 250", got)
		}
	})

	t.Run("non-streaming uses the Total series", func(t *testing.T) {
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: latencyCandidates(1, 2),
			Runtime: map[uint]CandidateRuntime{
				1: {Total: []int64{40, 60}, TTFT: []int64{900, 900}},
				2: {Total: []int64{80, 100}, TTFT: []int64{1}},
			},
		}, StrategyDeps{})
		if err != nil || res.ProviderModelID != 1 || res.Cause != "latency_based" {
			t.Fatalf("result=%+v err=%v, want id=1 cause=latency_based", res, err)
		}
		if got := latencyDetailFloat(t, res, "avg_latency_ms"); got != 50 {
			t.Fatalf("avg_latency_ms = %v, want 50", got)
		}
		if got := latencyDetailFloat(t, res, "lowest_latency_ms"); got != 50 {
			t.Fatalf("lowest_latency_ms = %v, want 50", got)
		}
	})

	t.Run("falls back to the other series when the primary one is empty", func(t *testing.T) {
		// 流式且 TTFT 为空：回退 Total。
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: latencyCandidates(1, 2),
			Request:    RequestShape{Streaming: true},
			Runtime: map[uint]CandidateRuntime{
				1: {Total: []int64{120, 180}}, // 均值 150
				2: {TTFT: []int64{500}, Total: []int64{1}},
			},
		}, StrategyDeps{})
		if err != nil || res.ProviderModelID != 1 || res.Cause != "latency_based" {
			t.Fatalf("streaming fallback: result=%+v err=%v, want id=1 cause=latency_based", res, err)
		}
		if got := latencyDetailFloat(t, res, "avg_latency_ms"); got != 150 {
			t.Fatalf("streaming fallback avg_latency_ms = %v, want 150", got)
		}

		// 非流式且 Total 为空：回退 TTFT。候选 1 有 Total 样本（999）不回退；
		// 候选 2 的 Total 为空，回退 TTFT=20。
		res, err = s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: latencyCandidates(1, 2),
			Runtime: map[uint]CandidateRuntime{
				1: {TTFT: []int64{70}, Total: []int64{999}},
				2: {TTFT: []int64{20}},
			},
		}, StrategyDeps{})
		if err != nil || res.ProviderModelID != 2 || res.Cause != "latency_based" {
			t.Fatalf("non-streaming fallback: result=%+v err=%v, want id=2 cause=latency_based", res, err)
		}
		if got := latencyDetailFloat(t, res, "avg_latency_ms"); got != 20 {
			t.Fatalf("non-streaming fallback avg_latency_ms = %v, want 20", got)
		}
	})

	t.Run("uses the mean of the most recent max_samples samples", func(t *testing.T) {
		res, err := s.Select(context.Background(), json.RawMessage(`{"max_samples":3}`), RouteInput{
			Candidates: latencyCandidates(1, 2),
			Request:    RequestShape{Streaming: true},
			Runtime: map[uint]CandidateRuntime{
				1: {TTFT: []int64{1000, 10, 20, 30}}, // 最近 3 条均值 20
				2: {TTFT: []int64{100}},
			},
		}, StrategyDeps{})
		if err != nil || res.ProviderModelID != 1 || res.Cause != "latency_based" {
			t.Fatalf("result=%+v err=%v, want id=1 cause=latency_based", res, err)
		}
		if got := latencyDetailFloat(t, res, "avg_latency_ms"); got != 20 {
			t.Fatalf("avg_latency_ms = %v, want 20", got)
		}
	})

	t.Run("missing samples count as 0ms warm-up", func(t *testing.T) {
		// 无 Runtime 快照：全部候选 0ms，全部在阈值内，随机选。
		for pick, wantID := range []uint{1, 2} {
			res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
				Candidates: latencyCandidates(1, 2),
				Runtime:    nil,
				RandIntn: func(n int) int {
					if n != 2 {
						t.Fatalf("randIntn n = %d, want 2 warm-up candidates", n)
					}
					return pick
				},
			}, StrategyDeps{})
			if err != nil || res.ProviderModelID != wantID || res.Cause != "latency_based" {
				t.Fatalf("pick=%d: result=%+v err=%v, want id=%d cause=latency_based", pick, res, err, wantID)
			}
			if got := latencyDetailFloat(t, res, "avg_latency_ms"); got != 0 {
				t.Fatalf("pick=%d: avg_latency_ms = %v, want 0", pick, got)
			}
			if got := latencyDetailFloat(t, res, "lowest_latency_ms"); got != 0 {
				t.Fatalf("pick=%d: lowest_latency_ms = %v, want 0", pick, got)
			}
		}

		// Runtime 有条目但两个序列都为空：同样按 0ms 预热。
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: latencyCandidates(3, 4),
			Runtime:    map[uint]CandidateRuntime{3: {}, 4: {TTFT: nil, Total: nil}},
			RandIntn:   func(n int) int { return 1 % n },
		}, StrategyDeps{})
		if err != nil || res.ProviderModelID != 4 || res.Cause != "latency_based" {
			t.Fatalf("empty series: result=%+v err=%v, want id=4 cause=latency_based", res, err)
		}
		if got := latencyDetailFloat(t, res, "avg_latency_ms"); got != 0 {
			t.Fatalf("empty series avg_latency_ms = %v, want 0", got)
		}
	})

	t.Run("buffer_percent widens the eligible range", func(t *testing.T) {
		runtime := map[uint]CandidateRuntime{
			1: {TTFT: []int64{100}},
			2: {TTFT: []int64{150}}, // 最低 100 × (1+50%) = 150，恰好命中阈值
			3: {TTFT: []int64{151}}, // 超出阈值，必须剔除
		}
		for pick, wantID := range []uint{1, 2} {
			res, err := s.Select(context.Background(), json.RawMessage(`{"buffer_percent":50}`), RouteInput{
				Candidates: latencyCandidates(1, 2, 3),
				Request:    RequestShape{Streaming: true},
				Runtime:    runtime,
				RandIntn: func(n int) int {
					if n != 2 {
						t.Fatalf("randIntn n = %d, want 2 candidates within buffer", n)
					}
					return pick
				},
			}, StrategyDeps{})
			if err != nil || res.ProviderModelID != wantID || res.Cause != "latency_based" {
				t.Fatalf("pick=%d: result=%+v err=%v, want id=%d cause=latency_based", pick, res, err, wantID)
			}
			if got := latencyDetailFloat(t, res, "lowest_latency_ms"); got != 100 {
				t.Fatalf("pick=%d: lowest_latency_ms = %v, want 100", pick, got)
			}
			wantAvg := float64(100)
			if wantID == 2 {
				wantAvg = 150
			}
			if got := latencyDetailFloat(t, res, "avg_latency_ms"); got != wantAvg {
				t.Fatalf("pick=%d: avg_latency_ms = %v, want %v", pick, got, wantAvg)
			}
		}

		// 默认 buffer_percent=0：只有最低值 100 在阈值内。
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: latencyCandidates(1, 2, 3),
			Request:    RequestShape{Streaming: true},
			Runtime:    runtime,
			RandIntn: func(int) int {
				t.Fatal("RandIntn must not be called with buffer_percent=0 and a unique minimum")
				return 0
			},
		}, StrategyDeps{})
		if err != nil || res.ProviderModelID != 1 || res.Cause != "latency_based" {
			t.Fatalf("buffer 0: result=%+v err=%v, want id=1 cause=latency_based", res, err)
		}
	})

	t.Run("ties within the range are broken randomly", func(t *testing.T) {
		for pick, wantID := range []uint{2, 3} {
			res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
				Candidates: latencyCandidates(1, 2, 3),
				Request:    RequestShape{Streaming: true},
				Runtime: map[uint]CandidateRuntime{
					1: {TTFT: []int64{50}},
					2: {TTFT: []int64{10}},
					3: {TTFT: []int64{10}},
				},
				RandIntn: func(n int) int {
					if n != 2 {
						t.Fatalf("randIntn n = %d, want 2 tied candidates", n)
					}
					return pick
				},
			}, StrategyDeps{})
			if err != nil || res.ProviderModelID != wantID || res.Cause != "latency_based" {
				t.Fatalf("pick=%d: result=%+v err=%v, want id=%d cause=latency_based", pick, res, err, wantID)
			}
			if got := latencyDetailFloat(t, res, "avg_latency_ms"); got != 10 {
				t.Fatalf("pick=%d: avg_latency_ms = %v, want 10", pick, got)
			}
			if got := latencyDetailFloat(t, res, "lowest_latency_ms"); got != 10 {
				t.Fatalf("pick=%d: lowest_latency_ms = %v, want 10", pick, got)
			}
		}
	})

	t.Run("single candidate short circuits", func(t *testing.T) {
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: latencyCandidates(5),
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

	t.Run("filters over-limit candidates before comparing latency", func(t *testing.T) {
		in := RouteInput{
			Candidates: []model.Candidate{
				{ProviderModelID: 1, RPMLimit: 5},
				{ProviderModelID: 2},
				{ProviderModelID: 3, TPMLimit: 10},
				{ProviderModelID: 4, TPMLimit: 10},
			},
			Request: RequestShape{Streaming: true, EstimatedInputTokens: 6},
			Runtime: map[uint]CandidateRuntime{
				1: {RPM: 5, TTFT: []int64{1}},  // RPM 5+1>5：剔除（最低延迟也不能选）
				2: {TTFT: []int64{30}},         // 保留
				3: {TPM: 3, TTFT: []int64{50}}, // TPM 3+6=9<=10：保留
				4: {TPM: 5, TTFT: []int64{1}},  // TPM 5+6=11>10：剔除
			},
			RandIntn: func(int) int {
				t.Fatal("RandIntn must not be called when the minimum among eligible candidates is unique")
				return 0
			},
		}
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 2 || res.Cause != "latency_based" {
			t.Fatalf("result=%+v err=%v, want id=2 cause=latency_based", res, err)
		}
		if got := latencyDetailFloat(t, res, "avg_latency_ms"); got != 30 {
			t.Fatalf("avg_latency_ms = %v, want 30", got)
		}

		// 估算输入升到 8：候选 3 的 TPM 3+8=11>10 也超限，只剩候选 2。
		in.Request.EstimatedInputTokens = 8
		in.RandIntn = func(int) int {
			t.Fatal("RandIntn must not be called with one eligible candidate")
			return 0
		}
		res, err = s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 2 || res.Cause != "single_candidate" {
			t.Fatalf("result=%+v err=%v, want id=2 cause=single_candidate", res, err)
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
				1: {RPM: 1, Total: []int64{1}},
				2: {TPM: 10, Total: []int64{2}},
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

	t.Run("invalid persisted config falls back to defaults", func(t *testing.T) {
		// 落库配置已经过 ValidateConfig；直接给非法 JSON 时按默认值（max_samples=10）容错。
		// 候选 1 全部 11 条均值约 98.9，最近 10 条均值 8.8；候选 2 为 50。
		// 若错误地用了全部样本会选候选 2，按默认 10 条则应选候选 1。
		res, err := s.Select(context.Background(), json.RawMessage(`{bad`), RouteInput{
			Candidates: latencyCandidates(1, 2),
			Request:    RequestShape{Streaming: true},
			Runtime: map[uint]CandidateRuntime{
				1: {TTFT: []int64{1000, 10, 20, 30, 1, 2, 3, 4, 5, 6, 7}},
				2: {TTFT: []int64{50}},
			},
		}, StrategyDeps{})
		if err != nil || res.ProviderModelID != 1 || res.Cause != "latency_based" {
			t.Fatalf("result=%+v err=%v, want id=1 cause=latency_based", res, err)
		}
		if got := latencyDetailFloat(t, res, "avg_latency_ms"); got != 8.8 {
			t.Fatalf("avg_latency_ms = %v, want 8.8", got)
		}
	})

	// 冷却过滤在 selectCandidate 统一完成：策略本身不重复剔除冷却候选。
	t.Run("cooldown filtering is left to selectCandidate", func(t *testing.T) {
		in := RouteInput{
			ServiceModel: &model.ServiceModel{ID: 7},
			Candidates:   latencyCandidates(1, 2, 3),
			Request:      RequestShape{Streaming: true},
			Runtime: map[uint]CandidateRuntime{
				1: {TTFT: []int64{1}, Cooldown: true},
				2: {TTFT: []int64{10}},
				3: {TTFT: []int64{20}},
			},
		}
		direct, err := s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || direct.ProviderModelID != 1 || direct.Cause != "latency_based" {
			t.Fatalf("direct Select result=%+v err=%v, want id=1 (strategy must not filter cooldown)", direct, err)
		}
		chosen, res := selectCandidate(context.Background(), s, json.RawMessage(`{}`), in, StrategyDeps{})
		if chosen.ProviderModelID != 2 || res.ProviderModelID != 2 || res.Cause != "latency_based" {
			t.Fatalf("selectCandidate chosen=%+v result=%+v, want id=2 cause=latency_based", chosen, res)
		}
		if got := latencyDetailFloat(t, res, "avg_latency_ms"); got != 10 {
			t.Fatalf("avg_latency_ms = %v, want 10", got)
		}
	})
}

func TestLatencyIsRuntimeAware(t *testing.T) {
	if !strategyUsesRuntime(latencyStrategy{}) {
		t.Fatal("latency-based must be runtime-aware: it needs TTFT/Total and RPM/TPM")
	}
	s, err := StrategyByName("latency-based")
	if err != nil {
		t.Fatalf("latency-based is not registered: %v", err)
	}
	if !strategyUsesRuntime(s) {
		t.Fatal("registered latency-based must be runtime-aware")
	}
}
