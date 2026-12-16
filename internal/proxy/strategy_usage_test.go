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

// 本文件用同包白盒测试钉住 usage-based 策略：
// 超限过滤（RPM/TPM 边界、估算输入影响 TPM 边界）、按 Runtime[id].TPM 取最低并列随机、
// RPM 只参与过滤不参与选择、单候选短路、全部超限/空候选错误、缺失 Runtime 按 0 TPM、
// 空配置校验（含字面量 null）、冷却交给 selectCandidate、Describe 字段与 RuntimeAware 标记。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"aigate/internal/model"
)

func usageCandidates(ids ...uint) []model.Candidate {
	out := make([]model.Candidate, 0, len(ids))
	for _, id := range ids {
		out = append(out, model.Candidate{ProviderModelID: id})
	}
	return out
}

func TestUsageBasedValidateConfig(t *testing.T) {
	s := usageBasedStrategy{}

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

func TestUsageBasedDescribe(t *testing.T) {
	d := usageBasedStrategy{}.Describe()
	if d.Name != "usage-based" || d.Title != "Usage based" {
		t.Fatalf("descriptor = %+v, want name=usage-based title=Usage based", d)
	}
	if len(d.Fields) != 0 {
		t.Fatalf("fields = %+v, want none (usage-based has no configuration)", d.Fields)
	}
}

func TestUsageBasedSelect(t *testing.T) {
	s := usageBasedStrategy{}

	t.Run("picks the candidate with the lowest TPM usage", func(t *testing.T) {
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: usageCandidates(1, 2, 3),
			Runtime: map[uint]CandidateRuntime{
				1: {TPM: 900, RPM: 11},
				2: {TPM: 100, RPM: 7},
				3: {TPM: 500, RPM: 2},
			},
			RandIntn: func(int) int {
				t.Fatal("RandIntn must not be called when the minimum TPM is unique")
				return 0
			},
		}, StrategyDeps{})
		if err != nil {
			t.Fatalf("Select: %v", err)
		}
		if res.ProviderModelID != 2 || res.Cause != "usage_based" {
			t.Fatalf("result = %+v, want id=2 cause=usage_based", res)
		}
		if got := res.Detail["tpm"]; got != int64(100) {
			t.Fatalf("detail tpm = %v, want int64(100)", got)
		}
		if got := res.Detail["rpm"]; got != int64(7) {
			t.Fatalf("detail rpm = %v, want int64(7)", got)
		}
	})

	t.Run("RPM only filters; TPM drives the selection", func(t *testing.T) {
		// 两个候选都未配置限额：RPM 高的候选只要 TPM 更低就应胜出。
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: usageCandidates(1, 2),
			Runtime: map[uint]CandidateRuntime{
				1: {TPM: 10, RPM: 100},
				2: {TPM: 20, RPM: 0},
			},
			RandIntn: func(int) int {
				t.Fatal("RandIntn must not be called when the minimum TPM is unique")
				return 0
			},
		}, StrategyDeps{})
		if err != nil || res.ProviderModelID != 1 || res.Cause != "usage_based" {
			t.Fatalf("result=%+v err=%v, want id=1 cause=usage_based", res, err)
		}
		if got := res.Detail["tpm"]; got != int64(10) {
			t.Fatalf("detail tpm = %v, want int64(10)", got)
		}
		if got := res.Detail["rpm"]; got != int64(100) {
			t.Fatalf("detail rpm = %v, want int64(100) (chosen candidate's RPM)", got)
		}
	})

	t.Run("ties are broken randomly among the minimum in candidate order", func(t *testing.T) {
		runtime := map[uint]CandidateRuntime{
			1: {TPM: 3, RPM: 100},
			2: {TPM: 1, RPM: 4},
			3: {TPM: 1, RPM: 9},
		}
		// 并列候选按候选顺序收集：[2, 3]；pick 0 → 2、pick 1 → 3。
		for pick, want := range []struct {
			id  uint
			rpm int64
		}{{2, 4}, {3, 9}} {
			res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
				Candidates: usageCandidates(1, 2, 3),
				Runtime:    runtime,
				RandIntn: func(n int) int {
					if n != 2 {
						t.Fatalf("randIntn n = %d, want 2 tied candidates", n)
					}
					return pick
				},
			}, StrategyDeps{})
			if err != nil || res.ProviderModelID != want.id || res.Cause != "usage_based" {
				t.Fatalf("pick=%d: result=%+v err=%v, want id=%d cause=usage_based", pick, res, err, want.id)
			}
			if got := res.Detail["tpm"]; got != int64(1) {
				t.Fatalf("pick=%d: detail tpm = %v, want int64(1)", pick, got)
			}
			if got := res.Detail["rpm"]; got != want.rpm {
				t.Fatalf("pick=%d: detail rpm = %v, want %d", pick, got, want.rpm)
			}
		}
	})

	t.Run("filters over-limit candidates at the RPM and TPM boundaries before comparing TPM", func(t *testing.T) {
		in := RouteInput{
			Candidates: []model.Candidate{
				{ProviderModelID: 1, RPMLimit: 5},
				{ProviderModelID: 2, TPMLimit: 10},
				{ProviderModelID: 3, TPMLimit: 10},
				{ProviderModelID: 4, TPMLimit: 10},
				{ProviderModelID: 5, RPMLimit: 5},
			},
			Request: RequestShape{EstimatedInputTokens: 5},
			Runtime: map[uint]CandidateRuntime{
				1: {TPM: 0, RPM: 5}, // RPM 5+1=6>5：剔除（TPM 最低也不能选）
				2: {TPM: 4, RPM: 0}, // TPM 4+5=9<=10：保留
				3: {TPM: 5, RPM: 0}, // TPM 5+5=10<=10：恰好在上限内，保留
				4: {TPM: 6, RPM: 0}, // TPM 6+5=11>10：剔除
				5: {TPM: 2, RPM: 4}, // RPM 4+1=5<=5：保留，且是保留候选里 TPM 最低者
			},
			RandIntn: func(int) int {
				t.Fatal("RandIntn must not be called when the minimum among eligible candidates is unique")
				return 0
			},
		}
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 5 || res.Cause != "usage_based" {
			t.Fatalf("result=%+v err=%v, want id=5 cause=usage_based", res, err)
		}
		if got := res.Detail["tpm"]; got != int64(2) {
			t.Fatalf("detail tpm = %v, want int64(2)", got)
		}
		if got := res.Detail["rpm"]; got != int64(4) {
			t.Fatalf("detail rpm = %v, want int64(4)", got)
		}
	})

	t.Run("estimated input tokens shift the TPM filter boundary", func(t *testing.T) {
		in := RouteInput{
			Candidates: []model.Candidate{
				{ProviderModelID: 1, TPMLimit: 10},
				{ProviderModelID: 2},
			},
			Request: RequestShape{EstimatedInputTokens: 5},
			Runtime: map[uint]CandidateRuntime{
				1: {TPM: 5},
				2: {TPM: 6},
			},
		}
		// 候选 1：5+5=10 恰在上限内，TPM 低于候选 2。
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 1 || res.Cause != "usage_based" {
			t.Fatalf("at boundary: result=%+v err=%v, want id=1 cause=usage_based", res, err)
		}
		if got := res.Detail["tpm"]; got != int64(5) {
			t.Fatalf("at boundary: detail tpm = %v, want int64(5)", got)
		}

		// 估算输入升到 6：候选 1 的 5+6=11>10 超限，只剩候选 2。
		in.Request.EstimatedInputTokens = 6
		in.RandIntn = func(int) int {
			t.Fatal("RandIntn must not be called with one eligible candidate")
			return 0
		}
		res, err = s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 2 || res.Cause != "single_candidate" {
			t.Fatalf("over boundary: result=%+v err=%v, want id=2 cause=single_candidate", res, err)
		}
	})

	t.Run("missing runtime entries count as zero TPM", func(t *testing.T) {
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: usageCandidates(1, 2),
			Runtime:    map[uint]CandidateRuntime{1: {TPM: 1, RPM: 3}},
			RandIntn: func(int) int {
				t.Fatal("RandIntn must not be called when the missing entry wins uniquely")
				return 0
			},
		}, StrategyDeps{})
		if err != nil || res.ProviderModelID != 2 || res.Cause != "usage_based" {
			t.Fatalf("missing entry: result=%+v err=%v, want id=2 cause=usage_based", res, err)
		}
		if got := res.Detail["tpm"]; got != int64(0) {
			t.Fatalf("missing entry: detail tpm = %v, want int64(0)", got)
		}
		if got := res.Detail["rpm"]; got != int64(0) {
			t.Fatalf("missing entry: detail rpm = %v, want int64(0)", got)
		}

		// nil Runtime：全部候选按 0 TPM 并列，随机选。
		res, err = s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: usageCandidates(3, 4),
			RandIntn: func(n int) int {
				if n != 2 {
					t.Fatalf("randIntn n = %d, want 2 tied candidates", n)
				}
				return 1
			},
		}, StrategyDeps{})
		if err != nil || res.ProviderModelID != 4 || res.Cause != "usage_based" {
			t.Fatalf("nil runtime: result=%+v err=%v, want id=4 cause=usage_based", res, err)
		}
		if got := res.Detail["tpm"]; got != int64(0) {
			t.Fatalf("nil runtime: detail tpm = %v, want int64(0)", got)
		}
		if got := res.Detail["rpm"]; got != int64(0) {
			t.Fatalf("nil runtime: detail rpm = %v, want int64(0)", got)
		}
	})

	t.Run("single candidate short circuits", func(t *testing.T) {
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: usageCandidates(5),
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

	t.Run("all candidates over limit returns errNoCandidateWithinLimits", func(t *testing.T) {
		in := RouteInput{
			Candidates: []model.Candidate{
				{ProviderModelID: 1, RPMLimit: 1},
				{ProviderModelID: 2, TPMLimit: 10},
			},
			Request: RequestShape{EstimatedInputTokens: 1},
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
			Candidates:   usageCandidates(1, 2, 3),
			Runtime: map[uint]CandidateRuntime{
				1: {TPM: 0, RPM: 1, Cooldown: true},
				2: {TPM: 10, RPM: 2},
				3: {TPM: 20, RPM: 3},
			},
		}
		direct, err := s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || direct.ProviderModelID != 1 || direct.Cause != "usage_based" {
			t.Fatalf("direct Select result=%+v err=%v, want id=1 (strategy must not filter cooldown)", direct, err)
		}
		chosen, res := selectCandidate(context.Background(), s, json.RawMessage(`{}`), in, StrategyDeps{})
		if chosen.ProviderModelID != 2 || res.ProviderModelID != 2 || res.Cause != "usage_based" {
			t.Fatalf("selectCandidate chosen=%+v result=%+v, want id=2 cause=usage_based", chosen, res)
		}
		if got := res.Detail["tpm"]; got != int64(10) {
			t.Fatalf("selectCandidate detail tpm = %v, want int64(10)", got)
		}
		if got := res.Detail["rpm"]; got != int64(2) {
			t.Fatalf("selectCandidate detail rpm = %v, want int64(2)", got)
		}
	})
}

func TestUsageBasedIsRuntimeAware(t *testing.T) {
	if !strategyUsesRuntime(usageBasedStrategy{}) {
		t.Fatal("usage-based must be runtime-aware: it needs TPM and RPM")
	}
	s, err := StrategyByName("usage-based")
	if err != nil {
		t.Fatalf("usage-based is not registered: %v", err)
	}
	if !strategyUsesRuntime(s) {
		t.Fatal("registered usage-based must be runtime-aware")
	}
}
