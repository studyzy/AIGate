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

// 本文件钉住策略层的运行态接入：fetchRuntime 的按需快照合并、selectCandidate 的冷却过滤
// 与 RouteInput 透传、请求形态的流式/TPM 预留，以及 Preview 的 Runtime/RandIntn 注入。
// 5 个新策略尚未实现：按预检裁决只用 decision 与测试内的 RuntimeAware 桩，不引用具体新策略。

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"aigate/internal/model"
	"aigate/internal/ratelimit"
	"aigate/internal/routemetrics"
)

// stubMetrics 是可观测的 routemetrics.Metrics 桩：记录 Snapshot 调用次数与上下文 deadline。
type stubMetrics struct {
	mu       sync.Mutex
	states   map[uint]routemetrics.State
	calls    int
	deadline time.Time
}

func (s *stubMetrics) Snapshot(ctx context.Context, ids []uint) map[uint]routemetrics.State {
	s.mu.Lock()
	s.calls++
	if d, ok := ctx.Deadline(); ok {
		s.deadline = d
	}
	states := s.states
	s.mu.Unlock()
	out := make(map[uint]routemetrics.State, len(ids))
	for _, id := range ids {
		if st, ok := states[id]; ok {
			out[id] = st
		}
	}
	return out
}

func (s *stubMetrics) Begin(context.Context, uint) routemetrics.Attempt { return stubAttempt{} }
func (s *stubMetrics) ObserveLatency(context.Context, uint, routemetrics.LatencyKind, time.Duration) {
}
func (s *stubMetrics) Close() error { return nil }

func (s *stubMetrics) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *stubMetrics) snapshotDeadline() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deadline
}

type stubAttempt struct{}

func (stubAttempt) Finish(routemetrics.Outcome) {}

// stubUsage 是可观测的 ratelimit.Limiter 桩：只实现 Snapshot 语义，其余方法为空操作。
type stubUsage struct {
	mu       sync.Mutex
	usage    map[string]int64
	err      error
	calls    int
	scopes   []ratelimit.Scope
	deadline time.Time
}

func (s *stubUsage) Reserve(context.Context, []ratelimit.Scope, int, time.Time) (ratelimit.Decision, error) {
	return ratelimit.Decision{Allowed: true}, nil
}

func (s *stubUsage) Settle(context.Context, []ratelimit.Scope, int64) error { return nil }

func (s *stubUsage) Snapshot(ctx context.Context, scopes []ratelimit.Scope, _ time.Time) (map[string]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.scopes = append([]ratelimit.Scope(nil), scopes...)
	if d, ok := ctx.Deadline(); ok {
		s.deadline = d
	}
	if s.err != nil {
		return nil, s.err
	}
	out := make(map[string]int64, len(s.usage))
	for k, v := range s.usage {
		out[k] = v
	}
	return out, nil
}

func (s *stubUsage) Close() error { return nil }

func (s *stubUsage) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *stubUsage) snapshotScopes() []ratelimit.Scope {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ratelimit.Scope(nil), s.scopes...)
}

func (s *stubUsage) snapshotDeadline() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deadline
}

// recordingStrategy 记录收到的 RouteInput；默认选中候选集首个，并声明 RuntimeAware
// （预览用例把它注册进全局策略表，用来验证 Preview 注入 Runtime/RandIntn）。
type recordingStrategy struct {
	mu     sync.Mutex
	inputs []RouteInput
}

func (*recordingStrategy) Name() string { return "recording-runtime" }

func (*recordingStrategy) Describe() StrategyDescriptor {
	return StrategyDescriptor{Name: "recording-runtime"}
}

func (*recordingStrategy) ValidateConfig(context.Context, string) (json.RawMessage, error) {
	return json.RawMessage("{}"), nil
}

func (*recordingStrategy) usesRuntimeMetrics() {}

func (s *recordingStrategy) Select(
	_ context.Context, _ json.RawMessage, in RouteInput, _ StrategyDeps,
) (RouteResult, error) {
	s.mu.Lock()
	s.inputs = append(s.inputs, in)
	s.mu.Unlock()
	return RouteResult{ProviderModelID: in.Candidates[0].ProviderModelID, Cause: "recording"}, nil
}

func (s *recordingStrategy) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inputs = nil
}

func (s *recordingStrategy) lastInput(t *testing.T) RouteInput {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.inputs) == 0 {
		t.Fatal("strategy was not called")
	}
	return s.inputs[len(s.inputs)-1]
}

// previewTestStrategy 是预览用例临时注册进全局策略表的录制策略（用例结束即摘除，
// 避免污染其它用例对策略目录的断言）。
var previewTestStrategy = &recordingStrategy{}

func runtimeCandidates() []model.Candidate {
	return []model.Candidate{
		{ProviderModelID: 9, Priority: 2, ModelID: "late"},
		{ProviderModelID: 3, Priority: 1, ModelID: "third"},
		{ProviderModelID: 2, Priority: 1, ModelID: "first"},
	}
}

func candidateIDs(cands []model.Candidate) []uint {
	ids := make([]uint, 0, len(cands))
	for _, c := range cands {
		ids = append(ids, c.ProviderModelID)
	}
	return ids
}

// fetchRuntime 只对 RuntimeAware 策略取快照；decision 不取。
func TestFetchRuntime(t *testing.T) {
	cands := []model.Candidate{{ProviderModelID: 2}, {ProviderModelID: 3}}

	t.Run("non runtime-aware strategy returns nil without snapshots", func(t *testing.T) {
		metrics := &stubMetrics{states: map[uint]routemetrics.State{2: {Inflight: 1}}}
		usage := &stubUsage{usage: map[string]int64{upstreamRPMKey(2): 9}}
		h := &Handler{routerMetrics: metrics, rateLimiter: usage}
		got := h.fetchRuntime(context.Background(), decisionStrategy{}, cands)
		if got != nil {
			t.Fatalf("fetchRuntime = %+v, want nil for non-runtime-aware strategy", got)
		}
		if metrics.callCount() != 0 || usage.callCount() != 0 {
			t.Fatalf("snapshot calls = metrics %d usage %d, want 0", metrics.callCount(), usage.callCount())
		}
	})

	t.Run("merges routemetrics state and ratelimit usage", func(t *testing.T) {
		metrics := &stubMetrics{states: map[uint]routemetrics.State{
			2: {Inflight: 3, TTFT: []int64{10, 20}, Total: []int64{100, 200}, Cooldown: true},
			3: {Inflight: 1},
		}}
		usage := &stubUsage{usage: map[string]int64{
			upstreamRPMKey(2): 12,
			upstreamTPMKey(2): 3456,
			upstreamRPMKey(3): 1,
		}}
		h := &Handler{routerMetrics: metrics, rateLimiter: usage}
		got := h.fetchRuntime(context.Background(), &recordingStrategy{}, cands)
		if len(got) != 2 {
			t.Fatalf("runtime map = %+v, want entries for both candidates", got)
		}
		want2 := CandidateRuntime{
			Inflight: 3, RPM: 12, TPM: 3456,
			TTFT: []int64{10, 20}, Total: []int64{100, 200}, Cooldown: true,
		}
		if !reflect.DeepEqual(got[2], want2) {
			t.Fatalf("runtime[2] = %+v, want %+v", got[2], want2)
		}
		want3 := CandidateRuntime{Inflight: 1, RPM: 1}
		if !reflect.DeepEqual(got[3], want3) {
			t.Fatalf("runtime[3] = %+v, want %+v", got[3], want3)
		}
		if metrics.callCount() != 1 || usage.callCount() != 1 {
			t.Fatalf("snapshot calls = metrics %d usage %d, want 1 each",
				metrics.callCount(), usage.callCount())
		}
		if metrics.snapshotDeadline().IsZero() || usage.snapshotDeadline().IsZero() {
			t.Fatal("snapshot contexts must carry a timeout deadline")
		}
		if rem := time.Until(metrics.snapshotDeadline()); rem > 200*time.Millisecond {
			t.Fatalf("metrics snapshot deadline is %v away, want <= 200ms", rem)
		}
		scopes := usage.snapshotScopes()
		if len(scopes) != 4 {
			t.Fatalf("usage scopes = %+v, want rpm/tpm scopes for both candidates", scopes)
		}
		wantKeys := []string{upstreamRPMKey(2), upstreamTPMKey(2), upstreamRPMKey(3), upstreamTPMKey(3)}
		for i, scope := range scopes {
			if scope.Key != wantKeys[i] {
				t.Fatalf("scope[%d].Key = %q, want %q", i, scope.Key, wantKeys[i])
			}
		}
	})

	t.Run("ratelimit snapshot failure yields zero usage without failing", func(t *testing.T) {
		metrics := &stubMetrics{states: map[uint]routemetrics.State{2: {Inflight: 3, Cooldown: true}}}
		usage := &stubUsage{err: errors.New("redis down")}
		h := &Handler{routerMetrics: metrics, rateLimiter: usage}
		got := h.fetchRuntime(context.Background(), &recordingStrategy{}, cands)
		want := CandidateRuntime{Inflight: 3, Cooldown: true}
		if !reflect.DeepEqual(got[2], want) {
			t.Fatalf("runtime[2] = %+v, want %+v (usage zero on failure)", got[2], want)
		}
		if !reflect.DeepEqual(got[3], CandidateRuntime{}) {
			t.Fatalf("runtime[3] = %+v, want zero value", got[3])
		}
	})

	t.Run("nil metrics still returns zero runtime map", func(t *testing.T) {
		h := &Handler{rateLimiter: &stubUsage{usage: map[string]int64{upstreamRPMKey(2): 5}}}
		got := h.fetchRuntime(context.Background(), &recordingStrategy{}, cands)
		if got == nil {
			t.Fatal("runtime map = nil, want zero-valued entries for runtime-aware strategy")
		}
		if len(got) != 2 {
			t.Fatalf("runtime map = %+v, want entries for both candidates", got)
		}
		if !reflect.DeepEqual(got[2], CandidateRuntime{RPM: 5}) {
			t.Fatalf("runtime[2] = %+v, want only RPM merged from limiter", got[2])
		}
		if !reflect.DeepEqual(got[3], CandidateRuntime{}) {
			t.Fatalf("runtime[3] = %+v, want zero value", got[3])
		}

		h = &Handler{}
		got = h.fetchRuntime(context.Background(), &recordingStrategy{}, cands)
		if got == nil || len(got) != 2 {
			t.Fatalf("runtime map = %+v, want zero-valued entries for both candidates", got)
		}
		for _, id := range []uint{2, 3} {
			if !reflect.DeepEqual(got[id], CandidateRuntime{}) {
				t.Fatalf("runtime[%d] = %+v, want zero value", id, got[id])
			}
		}
	})
}

// Strategy 接口的 RuntimeAware 标记：decision 与普通桩为 false，声明了标记的为 true。
// 5 个新策略的标记断言留给各自任务与最终注册表测试（预检裁决）。
func TestStrategyUsesRuntime(t *testing.T) {
	if strategyUsesRuntime(decisionStrategy{}) {
		t.Fatal("decision must not be runtime-aware: its behaviour must stay unchanged")
	}
	if strategyUsesRuntime(stubSelect{}) {
		t.Fatal("a plain Strategy stub must not be runtime-aware")
	}
	if !strategyUsesRuntime(&recordingStrategy{}) {
		t.Fatal("a strategy implementing usesRuntimeMetrics must be runtime-aware")
	}
}

// selectCandidate 在策略前过滤冷却候选（全冷却 fail-open），并透传 Runtime/RandIntn，
// 最后仍按 (priority, provider_model_id) 排序把候选交给策略。
func TestSelectCandidate(t *testing.T) {
	now := time.Date(2026, 12, 17, 1, 2, 3, 0, time.UTC)

	t.Run("filters cooled-down candidates", func(t *testing.T) {
		strategy := &recordingStrategy{}
		chosen, result := selectCandidate(context.Background(), strategy, json.RawMessage("{}"), RouteInput{
			ServiceModel: &model.ServiceModel{ID: 7},
			Candidates:   runtimeCandidates(),
			Runtime: map[uint]CandidateRuntime{
				2: {Cooldown: true},
				3: {},
				9: {},
			},
			Now: now,
		}, StrategyDeps{})
		if chosen.ProviderModelID != 3 || result.ProviderModelID != 3 {
			t.Fatalf("chosen = %+v result = %+v, want surviving candidate 3", chosen, result)
		}
		if got := candidateIDs(strategy.lastInput(t).Candidates); !reflect.DeepEqual(got, []uint{3, 9}) {
			t.Fatalf("strategy candidates = %v, want [3 9] (cooled-down removed, sorted)", got)
		}
	})

	t.Run("all cooled keeps all candidates fail-open", func(t *testing.T) {
		strategy := &recordingStrategy{}
		chosen, _ := selectCandidate(context.Background(), strategy, json.RawMessage("{}"), RouteInput{
			ServiceModel: &model.ServiceModel{ID: 7},
			Candidates:   runtimeCandidates(),
			Runtime: map[uint]CandidateRuntime{
				2: {Cooldown: true},
				3: {Cooldown: true},
				9: {Cooldown: true},
			},
			Now: now,
		}, StrategyDeps{})
		if chosen.ProviderModelID != 2 {
			t.Fatalf("chosen = %+v, want first sorted candidate 2 when all are cooled down", chosen)
		}
		if got := candidateIDs(strategy.lastInput(t).Candidates); !reflect.DeepEqual(got, []uint{2, 3, 9}) {
			t.Fatalf("strategy candidates = %v, want all three candidates", got)
		}
	})

	t.Run("passes runtime and randintn through unchanged", func(t *testing.T) {
		strategy := &recordingStrategy{}
		runtime := map[uint]CandidateRuntime{
			2: {Inflight: 5, RPM: 11, TPM: 22},
			3: {Inflight: 1},
			9: {Inflight: 9, Cooldown: true},
		}
		injectCalls := 0
		injected := func(n int) int {
			injectCalls++
			return n - 1
		}
		chosen, result := selectCandidate(context.Background(), strategy, json.RawMessage("{}"), RouteInput{
			ServiceModel: &model.ServiceModel{ID: 7},
			Candidates:   runtimeCandidates(),
			Runtime:      runtime,
			Now:          now,
			RandIntn:     injected,
		}, StrategyDeps{})
		if chosen.ProviderModelID != 2 || result.Cause != "recording" {
			t.Fatalf("chosen = %+v result = %+v, want sorted first candidate 2 from strategy", chosen, result)
		}
		got := strategy.lastInput(t)
		if !reflect.DeepEqual(got.Runtime, runtime) {
			t.Fatalf("strategy Runtime = %+v, want %+v", got.Runtime, runtime)
		}
		if got.RandIntn == nil {
			t.Fatal("strategy RandIntn = nil, want injected random source")
		}
		if v := got.RandIntn(4); v != 3 {
			t.Fatalf("injected RandIntn(4) = %d, want 3", v)
		}
		if injectCalls != 1 {
			t.Fatalf("injected random calls = %d, want 1", injectCalls)
		}
		if !got.Now.Equal(now) {
			t.Fatalf("strategy Now = %v, want %v", got.Now, now)
		}
		if got.ServiceModel == nil || got.ServiceModel.ID != 7 {
			t.Fatalf("strategy ServiceModel = %+v, want ID 7", got.ServiceModel)
		}
		if ids := candidateIDs(got.Candidates); !reflect.DeepEqual(ids, []uint{2, 3}) {
			t.Fatalf("strategy candidates = %v, want [2 3] (candidate 9 cooled down)", ids)
		}
	})

	t.Run("nil runtime does not filter candidates", func(t *testing.T) {
		strategy := &recordingStrategy{}
		chosen, _ := selectCandidate(context.Background(), strategy, json.RawMessage("{}"), RouteInput{
			ServiceModel: &model.ServiceModel{ID: 7},
			Candidates:   runtimeCandidates(),
			Now:          now,
		}, StrategyDeps{})
		if chosen.ProviderModelID != 2 {
			t.Fatalf("chosen = %+v, want first sorted candidate 2", chosen)
		}
		got := strategy.lastInput(t)
		if got.Runtime != nil {
			t.Fatalf("strategy Runtime = %+v, want nil when caller did not fetch it", got.Runtime)
		}
		if ids := candidateIDs(got.Candidates); !reflect.DeepEqual(ids, []uint{2, 3, 9}) {
			t.Fatalf("strategy candidates = %v, want all three sorted", ids)
		}
	})
}

// randIntn 是策略共用的随机源解析：注入优先、越界兜底、n<=1 恒为 0。
func TestRandIntn(t *testing.T) {
	called := false
	in := RouteInput{RandIntn: func(int) int { called = true; return 1 }}
	if got := randIntn(in, 1); got != 0 {
		t.Fatalf("randIntn(n=1) = %d, want 0", got)
	}
	if got := randIntn(in, 0); got != 0 {
		t.Fatalf("randIntn(n=0) = %d, want 0", got)
	}
	if called {
		t.Fatal("injected random source must not be called for n <= 1")
	}

	if got := randIntn(RouteInput{RandIntn: func(int) int { return 7 }}, 5); got != 2 {
		t.Fatalf("randIntn(7 mod 5) = %d, want 2", got)
	}
	if got := randIntn(RouteInput{RandIntn: func(int) int { return -1 }}, 5); got != 0 {
		t.Fatalf("randIntn(negative) = %d, want 0", got)
	}
	for i := 0; i < 20; i++ {
		if got := randIntn(RouteInput{}, 5); got < 0 || got >= 5 {
			t.Fatalf("default randIntn(5) = %d, want [0,5)", got)
		}
	}
}

// requestShape 填 Streaming 与 TPMReserveTokens（输入估算 + 输出预留），并安全处理非 bool 的 stream。
func TestRequestShapeStreaming(t *testing.T) {
	msg := []any{map[string]any{"role": "user", "content": "please explain runtime routing"}}
	body := map[string]any{"stream": true, "messages": msg}
	shape := requestShape(body)
	if !shape.Streaming {
		t.Fatal("Streaming = false, want true for stream=true")
	}
	if want := int(reserveTokens(body)); shape.TPMReserveTokens != want {
		t.Fatalf("TPMReserveTokens = %d, want %d (input estimate + output reserve)", shape.TPMReserveTokens, want)
	}
	if shape.TPMReserveTokens <= estimateInputTokens(body) {
		t.Fatalf("TPMReserveTokens = %d, want > estimated input %d", shape.TPMReserveTokens, estimateInputTokens(body))
	}

	cases := []struct {
		name string
		body map[string]any
		want bool
	}{
		{"missing stream", map[string]any{"messages": msg}, false},
		{"stream false", map[string]any{"stream": false, "messages": msg}, false},
		{"stream non-bool", map[string]any{"stream": "true", "messages": msg}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := requestShape(tc.body)
			if got.Streaming != tc.want {
				t.Fatalf("Streaming = %v, want %v", got.Streaming, tc.want)
			}
			if got.TPMReserveTokens <= 0 {
				t.Fatalf("TPMReserveTokens = %d, want > 0", got.TPMReserveTokens)
			}
		})
	}
}

// newPreviewFixture 建一个最小可预览的下游名：一个上游模型、一条 global 边与一个密钥绑定。
func newPreviewFixture(t *testing.T, strategyName string) (*model.Store, uint, uint, uint) {
	t.Helper()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "proxy-runtime-preview.db"))
	if err != nil {
		t.Fatalf("open preview store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate preview store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	pm := &model.ProviderModel{
		Provider:  "mock-provider",
		ModelID:   "up-a",
		ModelName: "name-up-a",
		URL:       "http://127.0.0.1:1",
		ModelType: model.ModelTypeOpenAI,
		QuotaDay:  -1,
		Enabled:   true,
	}
	if err := store.CreateProviderModel(ctx, pm); err != nil {
		t.Fatalf("create provider model: %v", err)
	}
	svc := &model.ServiceModel{
		Name:                "runtime-preview",
		Enabled:             true,
		RoutingStrategy:     strategyName,
		RoutingStrategyArgs: "{}",
	}
	if err := store.CreateServiceModel(ctx, svc); err != nil {
		t.Fatalf("create service model: %v", err)
	}
	target := &model.ServiceModelTarget{
		ServiceModelID:  svc.ID,
		ProviderModelID: pm.ID,
		Scope:           model.RouterScopeGlobal,
		Enabled:         true,
	}
	if err := store.CreateServiceModelTarget(ctx, target); err != nil {
		t.Fatalf("create service model target: %v", err)
	}
	key := &model.APIKey{
		Name:             "preview-key",
		ProxyTokenHash:   "preview-key-hash",
		ProxyTokenPrefix: "sk-test",
		Enabled:          true,
	}
	if err := store.CreateAPIKeyWithServiceModels(ctx, key, []uint{svc.ID}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	return store, svc.ID, key.ID, pm.ID
}

// Preview 对待评估的 RuntimeAware 策略注入合并后的 Runtime 与可注入的 RandIntn。
func TestPreviewRuntime(t *testing.T) {
	registerStrategy(previewTestStrategy)
	t.Cleanup(func() {
		strategiesMu.Lock()
		delete(strategies, previewTestStrategy.Name())
		strategiesMu.Unlock()
	})
	store, svcID, keyID, pmID := newPreviewFixture(t, previewTestStrategy.Name())
	// 预览没有准入/限流上下文：密钥与密钥模型上限按 0 处理，只有候选上游 TPM 上限参与封顶。
	// 把密钥与密钥模型上限设得更小，验证预览预留量仍由候选上限决定。
	if _, err := store.UpdateProviderModel(context.Background(), pmID, map[string]any{"tpm_limit": 500}); err != nil {
		t.Fatalf("set candidate tpm limit: %v", err)
	}
	if _, err := store.UpdateAPIKey(context.Background(), keyID, map[string]any{"tpm_limit": 10}); err != nil {
		t.Fatalf("set key tpm limit: %v", err)
	}
	if err := store.ReplaceAPIKeyModelRateLimits(context.Background(), keyID,
		[]model.APIKeyModelRateLimit{{ServiceModelID: svcID, TPMLimit: 20}}); err != nil {
		t.Fatalf("set key model tpm limit: %v", err)
	}

	metrics := &stubMetrics{states: map[uint]routemetrics.State{
		pmID: {Inflight: 4, TTFT: []int64{50}, Total: []int64{120}},
	}}
	usage := &stubUsage{usage: map[string]int64{
		upstreamRPMKey(pmID): 7,
		upstreamTPMKey(pmID): 700,
	}}
	h := NewHandler(store, nil, 429)
	h.SetRouterMetrics(metrics)
	h.SetRateLimiter(usage)

	oldRand := previewRandIntn
	var randN int
	previewRandIntn = func(n int) int {
		randN = n
		return 3
	}
	t.Cleanup(func() { previewRandIntn = oldRand })
	previewTestStrategy.reset()

	previewBody := map[string]any{
		"stream":     true,
		"messages":   []any{map[string]any{"role": "user", "content": "hello preview"}},
		"max_tokens": float64(4096),
	}
	out, err := h.Preview(context.Background(), svcID, keyID, previewBody)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if out.ProviderModelID != pmID || out.Cause != "recording" {
		t.Fatalf("Preview = %+v, want provider_model_id=%d cause=recording", out, pmID)
	}

	in := previewTestStrategy.lastInput(t)
	if in.Runtime == nil {
		t.Fatal("strategy Runtime = nil, want snapshot injected by Preview")
	}
	want := CandidateRuntime{
		Inflight: 4, RPM: 7, TPM: 700,
		TTFT: []int64{50}, Total: []int64{120},
	}
	if got := in.Runtime[pmID]; !reflect.DeepEqual(got, want) {
		t.Fatalf("strategy Runtime[%d] = %+v, want %+v", pmID, got, want)
	}
	if in.RandIntn == nil {
		t.Fatal("strategy RandIntn = nil, want injectable random source")
	}
	if got := in.RandIntn(5); got != 3 {
		t.Fatalf("injected RandIntn(5) = %d, want 3", got)
	}
	if randN != 5 {
		t.Fatalf("preview random source got n = %d, want 5", randN)
	}
	if !in.Request.Streaming {
		t.Fatal("strategy Request.Streaming = false, want true")
	}
	if want := int(reserveTokens(previewBody, 500)); in.Request.TPMReserveTokens != want {
		t.Fatalf("strategy Request.TPMReserveTokens = %d, want %d (candidate limit only, key/key-model limits 0)",
			in.Request.TPMReserveTokens, want)
	}
	if metrics.callCount() != 1 || usage.callCount() != 1 {
		t.Fatalf("preview snapshots = metrics %d usage %d, want 1 each",
			metrics.callCount(), usage.callCount())
	}
}
