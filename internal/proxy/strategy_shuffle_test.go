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

// 本文件用同包白盒测试钉住 simple-shuffle 策略：权重来自路由实例的
// routing_strategy_args JSON、缺失 key 使用 default_weight、超限候选过滤、
// 单候选短路、配置校验/规范化与 RuntimeAware 标记。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"aigate/internal/model"
)

func shuffleCandidates(ids ...uint) []model.Candidate {
	out := make([]model.Candidate, 0, len(ids))
	for _, id := range ids {
		out = append(out, model.Candidate{ProviderModelID: id})
	}
	return out
}

// 权重的累计区间：候选 1 [0,1)，候选 2 [1,4)，候选 3 [4,10)（缺失 key 用 default_weight=6）。
func TestSimpleShuffleWeightsFromRoutingInstanceArgs(t *testing.T) {
	s := shuffleStrategy{}
	cfg := json.RawMessage(`{"weights":{"1":1,"2":3},"default_weight":6}`)

	t.Run("picks by cumulative weight and reports weight in detail", func(t *testing.T) {
		cases := []struct {
			pick   int
			wantID uint
			wantW  int
		}{
			{0, 1, 1},
			{1, 2, 3},
			{3, 2, 3},
			{4, 3, 6},
			{9, 3, 6},
		}
		for _, tc := range cases {
			t.Run(fmt.Sprintf("pick=%d", tc.pick), func(t *testing.T) {
				in := RouteInput{
					Candidates: shuffleCandidates(1, 2, 3),
					Request:    RequestShape{EstimatedInputTokens: 10},
					RandIntn: func(n int) int {
						if n != 10 {
							t.Fatalf("total weight = %d, want 10 (1+3+default 6)", n)
						}
						return tc.pick
					},
				}
				res, err := s.Select(context.Background(), cfg, in, StrategyDeps{})
				if err != nil {
					t.Fatalf("Select(pick=%d): %v", tc.pick, err)
				}
				if res.ProviderModelID != tc.wantID || res.Cause != "simple_shuffle" {
					t.Fatalf("Select(pick=%d) = %+v, want id=%d cause=simple_shuffle", tc.pick, res, tc.wantID)
				}
				if got := res.Detail["weight"]; got != tc.wantW {
					t.Fatalf("Select(pick=%d) detail weight = %v, want %d", tc.pick, got, tc.wantW)
				}
				if got := res.Detail["default_weight"]; got != 6 {
					t.Fatalf("Select(pick=%d) detail default_weight = %v, want 6", tc.pick, got)
				}
			})
		}
	})

	t.Run("missing key uses default_weight", func(t *testing.T) {
		in := RouteInput{
			Candidates: shuffleCandidates(7, 8),
			RandIntn: func(n int) int {
				if n != 10 {
					t.Fatalf("total weight = %d, want 10 (4+default 6)", n)
				}
				return 4
			},
		}
		res, err := s.Select(context.Background(), json.RawMessage(`{"weights":{"7":4},"default_weight":6}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 8 || res.Cause != "simple_shuffle" {
			t.Fatalf("result=%+v err=%v, want id=8 cause=simple_shuffle", res, err)
		}
	})

	t.Run("weights for provider models outside candidates are ignored", func(t *testing.T) {
		in := RouteInput{
			Candidates: shuffleCandidates(1, 2, 3),
			RandIntn: func(n int) int {
				if n != 10 {
					t.Fatalf("total weight = %d, want 10 (unknown id 99 ignored)", n)
				}
				return 4
			},
		}
		res, err := s.Select(context.Background(),
			json.RawMessage(`{"weights":{"1":1,"2":3,"99":500},"default_weight":6}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 3 || res.Cause != "simple_shuffle" {
			t.Fatalf("result=%+v err=%v, want id=3 cause=simple_shuffle", res, err)
		}
	})

	t.Run("empty config gives every candidate weight 1", func(t *testing.T) {
		in := RouteInput{
			Candidates: shuffleCandidates(1, 2, 3),
			RandIntn: func(n int) int {
				if n != 3 {
					t.Fatalf("total weight = %d, want 3", n)
				}
				return 2
			},
		}
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 3 || res.Cause != "simple_shuffle" {
			t.Fatalf("result=%+v err=%v, want id=3 cause=simple_shuffle", res, err)
		}
		if res.Detail["weight"] != 1 || res.Detail["default_weight"] != 1 {
			t.Fatalf("detail = %+v, want weight=1 default_weight=1", res.Detail)
		}
	})

	t.Run("malformed stored config falls back to default weights", func(t *testing.T) {
		in := RouteInput{
			Candidates: shuffleCandidates(1, 2),
			RandIntn: func(n int) int {
				if n != 2 {
					t.Fatalf("total weight = %d, want 2", n)
				}
				return 1
			},
		}
		res, err := s.Select(context.Background(), json.RawMessage(`not-json`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 2 || res.Cause != "simple_shuffle" {
			t.Fatalf("result=%+v err=%v, want id=2 cause=simple_shuffle", res, err)
		}
	})
}

func TestSimpleShuffleSingleCandidateShortCircuits(t *testing.T) {
	s := shuffleStrategy{}
	noRand := func(int) int {
		t.Fatal("RandIntn must not be called when only one candidate is eligible")
		return 0
	}

	t.Run("single candidate", func(t *testing.T) {
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), RouteInput{
			Candidates: shuffleCandidates(5),
			RandIntn:   noRand,
		}, StrategyDeps{})
		if err != nil || res.ProviderModelID != 5 || res.Cause != "single_candidate" {
			t.Fatalf("result=%+v err=%v, want id=5 cause=single_candidate", res, err)
		}
	})

	t.Run("single candidate left after limit filtering", func(t *testing.T) {
		in := RouteInput{
			Candidates: []model.Candidate{
				{ProviderModelID: 1, RPMLimit: 5},
				{ProviderModelID: 2},
				{ProviderModelID: 3, TPMLimit: 10},
			},
			Request: RequestShape{EstimatedInputTokens: 10},
			Runtime: map[uint]CandidateRuntime{
				1: {RPM: 5},
				3: {TPM: 10},
			},
			RandIntn: noRand,
		}
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 2 || res.Cause != "single_candidate" {
			t.Fatalf("result=%+v err=%v, want id=2 cause=single_candidate", res, err)
		}
	})
}

func TestSimpleShuffleFiltersUpstreamLimitsBeforeWeighting(t *testing.T) {
	s := shuffleStrategy{}

	t.Run("over-limit candidate is excluded even with the highest weight", func(t *testing.T) {
		in := RouteInput{
			Candidates: []model.Candidate{
				{ProviderModelID: 1, RPMLimit: 5},
				{ProviderModelID: 2},
				{ProviderModelID: 3},
			},
			Request: RequestShape{EstimatedInputTokens: 10},
			Runtime: map[uint]CandidateRuntime{1: {RPM: 5}},
			RandIntn: func(n int) int {
				if n != 2 {
					t.Fatalf("total weight = %d, want 2 (candidate 1 filtered out)", n)
				}
				return 1
			},
		}
		res, err := s.Select(context.Background(),
			json.RawMessage(`{"weights":{"1":1000},"default_weight":1}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 3 || res.Cause != "simple_shuffle" {
			t.Fatalf("result=%+v err=%v, want id=3 cause=simple_shuffle", res, err)
		}
	})

	t.Run("RPM and TPM boundaries match the limiter used+inc>limit rule", func(t *testing.T) {
		candidates := []model.Candidate{
			{ProviderModelID: 1, RPMLimit: 5, TPMLimit: 10},
			{ProviderModelID: 2},
		}
		// RPM 4+1=5、TPM 5+5=10 均不超限：两个候选都保留，权重各 1，随机总数 2。
		in := RouteInput{
			Candidates: candidates,
			Request:    RequestShape{EstimatedInputTokens: 5},
			Runtime:    map[uint]CandidateRuntime{1: {RPM: 4, TPM: 5}},
			RandIntn: func(n int) int {
				if n != 2 {
					t.Fatalf("total weight = %d, want 2 at exact limits", n)
				}
				return 0
			},
		}
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 1 || res.Cause != "simple_shuffle" {
			t.Fatalf("at-limit result=%+v err=%v, want id=1 cause=simple_shuffle", res, err)
		}

		// RPM 5+1=6>5：候选 1 被剔除，只剩候选 2。
		in.Runtime = map[uint]CandidateRuntime{1: {RPM: 5, TPM: 5}}
		in.RandIntn = func(int) int {
			t.Fatal("RandIntn must not be called when filtering leaves one candidate")
			return 0
		}
		res, err = s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 2 || res.Cause != "single_candidate" {
			t.Fatalf("RPM over limit result=%+v err=%v, want id=2 cause=single_candidate", res, err)
		}

		// TPM 5+6=11>10：同样剔除候选 1。
		in.Runtime = map[uint]CandidateRuntime{1: {RPM: 4, TPM: 5}}
		in.Request.EstimatedInputTokens = 6
		res, err = s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 2 || res.Cause != "single_candidate" {
			t.Fatalf("TPM over limit result=%+v err=%v, want id=2 cause=single_candidate", res, err)
		}
	})

	t.Run("zero limits mean unlimited", func(t *testing.T) {
		in := RouteInput{
			Candidates: []model.Candidate{{ProviderModelID: 1}, {ProviderModelID: 2}},
			Request:    RequestShape{EstimatedInputTokens: 10},
			Runtime:    map[uint]CandidateRuntime{1: {RPM: 1 << 30, TPM: 1 << 40}},
			RandIntn: func(n int) int {
				if n != 2 {
					t.Fatalf("total weight = %d, want 2 with unlimited candidates", n)
				}
				return 0
			},
		}
		res, err := s.Select(context.Background(), json.RawMessage(`{}`), in, StrategyDeps{})
		if err != nil || res.ProviderModelID != 1 || res.Cause != "simple_shuffle" {
			t.Fatalf("result=%+v err=%v, want id=1 cause=simple_shuffle", res, err)
		}
	})

	t.Run("all candidates over limit returns errNoCandidateWithinLimits", func(t *testing.T) {
		in := RouteInput{
			Candidates: []model.Candidate{
				{ProviderModelID: 1, RPMLimit: 1},
				{ProviderModelID: 2, TPMLimit: 100},
			},
			Request: RequestShape{EstimatedInputTokens: 10},
			Runtime: map[uint]CandidateRuntime{
				1: {RPM: 1},
				2: {TPM: 100},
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
}

// 落库配置的规范化输出：空输入等价 "{}"，且总是同时写出 weights 与 default_weight。
func TestSimpleShuffleValidateConfig(t *testing.T) {
	s := shuffleStrategy{}

	t.Run("normalizes valid configs", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			want string
		}{
			{"empty input", "", `{"weights":{},"default_weight":1}`},
			{"empty object", "{}", `{"weights":{},"default_weight":1}`},
			{"weights only", `{"weights":{"12":3}}`, `{"weights":{"12":3},"default_weight":1}`},
			{"default weight only", `{"default_weight":10000}`, `{"weights":{},"default_weight":10000}`},
			{"upper bounds", `{"weights":{"1":1,"2":10000},"default_weight":10000}`,
				`{"weights":{"1":1,"2":10000},"default_weight":10000}`},
			{"empty weights", `{"weights":{},"default_weight":1}`, `{"weights":{},"default_weight":1}`},
		}
		for _, tc := range cases {
			got, err := s.ValidateConfig(context.Background(), tc.raw)
			if err != nil {
				t.Fatalf("%s: ValidateConfig(%s): %v", tc.name, tc.raw, err)
			}
			if string(got) != tc.want {
				t.Fatalf("%s: normalized = %s, want %s", tc.name, got, tc.want)
			}
		}
	})

	t.Run("rejects invalid configs", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
		}{
			{"not json", "{not json"},
			{"top-level array", `[]`},
			{"top-level string", `"x"`},
			{"top-level number", `1`},
			{"top-level null", `null`},
			{"top-level bool", `true`},
			{"trailing data", `{"weights":{}} {}`},
			{"unknown field", `{"unknown":1}`},
			{"unknown field alongside weights", `{"weights":{"1":1},"extra":true}`},
			{"weights array", `{"weights":[]}`},
			{"weights string", `{"weights":"1"}`},
			{"weights number", `{"weights":3}`},
			{"weights null", `{"weights":null}`},
			{"weights bool", `{"weights":true}`},
			{"weight zero", `{"weights":{"1":0}}`},
			{"weight negative", `{"weights":{"1":-1}}`},
			{"weight above max", `{"weights":{"1":10001}}`},
			{"weight fractional", `{"weights":{"1":1.5}}`},
			{"weight decimal", `{"weights":{"1":1.0}}`},
			{"weight exponent", `{"weights":{"1":1e2}}`},
			{"weight string", `{"weights":{"1":"3"}}`},
			{"weight bool", `{"weights":{"1":true}}`},
			{"weight null", `{"weights":{"1":null}}`},
			{"weight overflow", `{"weights":{"1":99999999999999999999}}`},
			{"key zero", `{"weights":{"0":1}}`},
			{"key negative", `{"weights":{"-1":1}}`},
			{"key plus sign", `{"weights":{"+1":1}}`},
			{"key leading zero", `{"weights":{"01":1}}`},
			{"key fractional", `{"weights":{"1.0":1}}`},
			{"key non numeric", `{"weights":{"abc":1}}`},
			{"key whitespace", `{"weights":{" 1":1}}`},
			{"key empty", `{"weights":{"":1}}`},
			{"key uint overflow", `{"weights":{"18446744073709551616":1}}`},
			{"default weight zero", `{"default_weight":0}`},
			{"default weight negative", `{"default_weight":-1}`},
			{"default weight above max", `{"default_weight":10001}`},
			{"default weight fractional", `{"default_weight":1.5}`},
			{"default weight decimal", `{"default_weight":1.0}`},
			{"default weight string", `{"default_weight":"2"}`},
			{"default weight null", `{"default_weight":null}`},
			{"default weight overflow", `{"default_weight":99999999999999999999}`},
		}
		for _, tc := range cases {
			got, err := s.ValidateConfig(context.Background(), tc.raw)
			if err == nil {
				t.Fatalf("%s: ValidateConfig(%s) = %s, want error", tc.name, tc.raw, got)
			}
		}
	})
}

func TestSimpleShuffleDescribe(t *testing.T) {
	d := shuffleStrategy{}.Describe()
	if d.Name != "simple-shuffle" || d.Title != "Weighted shuffle" {
		t.Fatalf("descriptor = %+v, want name=simple-shuffle title=Weighted shuffle", d)
	}
	fields := make(map[string]StrategyConfigField, len(d.Fields))
	for _, f := range d.Fields {
		fields[f.Key] = f
	}
	if len(fields) != 2 {
		t.Fatalf("fields = %+v, want exactly weights and default_weight", d.Fields)
	}
	weights, ok := fields["weights"]
	if !ok || weights.Type != "json" {
		t.Fatalf("weights field = %+v, want type json", weights)
	}
	if def, ok := weights.Default.(map[string]int); !ok || !reflect.DeepEqual(def, map[string]int{}) {
		t.Fatalf("weights default = %#v, want empty map[string]int", weights.Default)
	}
	dw, ok := fields["default_weight"]
	if !ok || dw.Type != "int" {
		t.Fatalf("default_weight field = %+v, want type int", dw)
	}
	if dw.Default != 1 || dw.Min == nil || *dw.Min != 1 || dw.Max == nil || *dw.Max != 10000 {
		t.Fatalf("default_weight bounds = %+v, want default 1 min 1 max 10000", dw)
	}
}

func TestSimpleShuffleIsRuntimeAware(t *testing.T) {
	if !strategyUsesRuntime(shuffleStrategy{}) {
		t.Fatal("simple-shuffle must be runtime-aware for cooldown filtering")
	}
	s, err := StrategyByName("simple-shuffle")
	if err != nil {
		t.Fatalf("simple-shuffle is not registered: %v", err)
	}
	if !strategyUsesRuntime(s) {
		t.Fatal("registered simple-shuffle must be runtime-aware")
	}
}
