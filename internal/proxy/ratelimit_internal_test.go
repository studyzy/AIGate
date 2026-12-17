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

// 白盒单测：数据面限流库的纯辅助函数、请求 scoped 租约状态与候选选择语义。
// 租约状态一律注入真实的进程内限流器，通过「后续 Reserve 是否放行」观察桶计数，
// 不用 mock 断言调用次数。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aigate/internal/model"
	"aigate/internal/ratelimit"
)

// reserveForTest 用给定 TPM 预留量试探桶的余量（会真实占用，故断言需按累计计数设计）。
func reserveForTest(t *testing.T, lim ratelimit.Limiter, scope ratelimit.Scope, tokens int) ratelimit.Decision {
	t.Helper()
	d, err := lim.Reserve(context.Background(), []ratelimit.Scope{scope}, tokens, time.Now())
	if err != nil {
		t.Fatalf("Reserve(%s, %d) error = %v", scope.Key, tokens, err)
	}
	return d
}

func tpmScopeForTest(key string) ratelimit.Scope {
	return ratelimit.Scope{Kind: ratelimit.TPM, Key: key, Limit: 100, Class: "key"}
}

func TestReserveTokens_DefaultsAndCap(t *testing.T) {
	// 空 body 的输入估算为 1（estimateInputTokens 的下限），无输出字段取 1024。
	if got := reserveTokens(map[string]any{}); got != 1025 {
		t.Fatalf("reserveTokens(empty) = %d, want 1025", got)
	}
	body := map[string]any{"max_output_tokens": float64(5000)}
	if got := reserveTokens(body, 1000); got != 1000 {
		t.Errorf("reserveTokens(cap 1000) = %d, want 1000", got)
	}
	if got := reserveTokens(body, 0, 0); got != 5001 {
		t.Errorf("reserveTokens(no cap) = %d, want 5001", got)
	}
	if got := reserveTokens(body, 3000, 2000); got != 2000 {
		t.Errorf("reserveTokens(min cap 2000) = %d, want 2000", got)
	}
	if got := reserveTokens(body, 100000, 300000); got < 1 {
		t.Errorf("reserveTokens = %d, want at least 1", got)
	}
	// 首个正数值字段生效；非数值与负数忽略。
	if got := outputReserve(map[string]any{"max_tokens": float64(77)}); got != 77 {
		t.Errorf("outputReserve(max_tokens) = %d, want 77", got)
	}
	if got := outputReserve(map[string]any{"max_tokens": 77, "max_completion_tokens": float64(88)}); got != 88 {
		t.Errorf("outputReserve(skip non-numeric) = %d, want 88", got)
	}
	if got := outputReserve(map[string]any{"max_tokens": float64(-1)}); got != defaultOutputReserve {
		t.Errorf("outputReserve(negative) = %d, want %d", got, defaultOutputReserve)
	}
}

func TestKeyScopes_OrderAndClasses(t *testing.T) {
	key := &model.APIKey{ID: 3, RPMLimit: 1, TPMLimit: 2}
	row := &model.APIKeyModelRateLimit{ServiceModelID: 7, RPMLimit: 3, TPMLimit: 4}
	want := []ratelimit.Scope{
		{Kind: ratelimit.RPM, Key: "key:3:rpm", Limit: 1, Class: "key"},
		{Kind: ratelimit.TPM, Key: "key:3:tpm", Limit: 2, Class: "key"},
		{Kind: ratelimit.RPM, Key: "key:3:model:7:rpm", Limit: 3, Class: "key-model"},
		{Kind: ratelimit.TPM, Key: "key:3:model:7:tpm", Limit: 4, Class: "key-model"},
	}
	got := keyScopes(key, row, 7)
	if len(got) != len(want) {
		t.Fatalf("keyScopes len = %d, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("keyScopes[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	// 只有 Limit>0 的桶参与；row 为 nil 时没有按模型桶。
	if got := keyScopes(&model.APIKey{ID: 3, RPMLimit: 1}, nil, 7); len(got) != 1 || got[0].Key != "key:3:rpm" {
		t.Errorf("keyScopes(no row) = %+v, want one overall rpm scope", got)
	}
	if got := keyScopes(&model.APIKey{ID: 3}, nil, 7); len(got) != 0 {
		t.Errorf("keyScopes(no limits) = %+v, want empty", got)
	}
}

func TestUpstreamScopes(t *testing.T) {
	got := upstreamScopes(&model.Resolved{ProviderModelID: 9, RPMLimit: 5})
	want := []ratelimit.Scope{
		{Kind: ratelimit.RPM, Key: "up:9:rpm", Limit: 5, Class: "upstream"},
		{Kind: ratelimit.TPM, Key: "up:9:tpm", Limit: 0, Class: "upstream"},
	}
	if len(got) != len(want) {
		t.Fatalf("upstreamScopes len = %d, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("upstreamScopes[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	// 无上限上游也始终返回两个 scope（Limit=0：只计数不拦截）。
	noLimits := upstreamScopes(&model.Resolved{ProviderModelID: 9})
	if len(noLimits) != 2 || noLimits[0].Key != "up:9:rpm" || noLimits[0].Limit != 0 ||
		noLimits[1].Key != "up:9:tpm" || noLimits[1].Kind != ratelimit.TPM || noLimits[1].Limit != 0 {
		t.Errorf("upstreamScopes(no limits) = %+v, want rpm then tpm with Limit 0", noLimits)
	}
	both := upstreamScopes(&model.Resolved{ProviderModelID: 9, RPMLimit: 5, TPMLimit: 6})
	if len(both) != 2 || both[0].Key != "up:9:rpm" || both[0].Class != "upstream" ||
		both[1].Key != "up:9:tpm" || both[1].Kind != ratelimit.TPM || both[1].Limit != 6 {
		t.Errorf("upstreamScopes(both) = %+v, want rpm then tpm", both)
	}
}

func TestRateLimitMessage(t *testing.T) {
	cases := []struct {
		class string
		kind  ratelimit.Kind
		want  string
	}{
		{"key", ratelimit.RPM, "Key rate limit exceeded (rpm)"},
		{"key", ratelimit.TPM, "Key rate limit exceeded (tpm)"},
		{"key-model", ratelimit.RPM, "Key model rate limit exceeded (rpm)"},
		{"key-model", ratelimit.TPM, "Key model rate limit exceeded (tpm)"},
		{"upstream", ratelimit.RPM, msgUpstreamRateLimit},
		{"upstream", ratelimit.TPM, msgUpstreamRateLimit},
		{"unknown", ratelimit.RPM, msgUpstreamRateLimit},
	}
	for _, tc := range cases {
		if got := rateLimitMessage(tc.class, tc.kind); got != tc.want {
			t.Errorf("rateLimitMessage(%q, %q) = %q, want %q", tc.class, tc.kind, got, tc.want)
		}
	}
}

func TestRateLimitState_SettleOnceAndRefund(t *testing.T) {
	lim := ratelimit.NewMemory()
	keyScope := tpmScopeForTest("test:key:tpm")
	upScope := tpmScopeForTest("test:up:tpm")
	// 模拟准入已占用：两个 TPM 桶各 60。
	if d := reserveForTest(t, lim, keyScope, 60); !d.Allowed {
		t.Fatal("seed key bucket failed")
	}
	if d := reserveForTest(t, lim, upScope, 60); !d.Allowed {
		t.Fatal("seed upstream bucket failed")
	}
	st := &rateLimitState{limiter: lim, reserved: 60}
	st.key = &rateLimitLease{scopes: []ratelimit.Scope{keyScope}, reserved: 60}
	st.setUpstream(&rateLimitLease{scopes: []ratelimit.Scope{upScope}, reserved: 60, providerModelID: 7})
	if got := st.reserve(); got != 60 {
		t.Fatalf("reserve() = %d, want 60", got)
	}

	// settle 用同一个 actual 结算 key 与匹配的 upstream：delta = 10-60 = -50，两桶各剩 10。
	st.settle(7, 10)
	if !st.keySettled || st.key != nil || st.upstream != nil {
		t.Fatalf("settle did not consume leases: %+v", st)
	}
	if d := reserveForTest(t, lim, keyScope, 90); !d.Allowed {
		t.Errorf("key bucket not settled to 10: %+v", d)
	}
	if d := reserveForTest(t, lim, upScope, 90); !d.Allowed {
		t.Errorf("upstream bucket not settled to 10: %+v", d)
	}
	// 再 settle 一次不得重复结算（两桶现为 100，1 个 token 都不该放行）。
	st.settle(7, 999)
	st.refundUpstream()
	if d := reserveForTest(t, lim, keyScope, 1); d.Allowed {
		t.Errorf("key bucket settled twice: %+v", d)
	}
	if d := reserveForTest(t, lim, upScope, 1); d.Allowed {
		t.Errorf("upstream bucket settled twice: %+v", d)
	}

	// 不匹配的 upstream 租约不被 settle 结算，留给兜底全额退回。
	lim2 := ratelimit.NewMemory()
	keyScope2 := tpmScopeForTest("test:key2:tpm")
	upScope2 := tpmScopeForTest("test:up2:tpm")
	reserveForTest(t, lim2, keyScope2, 60)
	reserveForTest(t, lim2, upScope2, 60)
	st2 := &rateLimitState{limiter: lim2, reserved: 60}
	st2.key = &rateLimitLease{scopes: []ratelimit.Scope{keyScope2}, reserved: 60}
	st2.setUpstream(&rateLimitLease{scopes: []ratelimit.Scope{upScope2}, reserved: 60, providerModelID: 8})
	st2.settle(7, 0)
	if st2.upstream == nil {
		t.Fatal("settle consumed an upstream lease with a different provider model ID")
	}
	if d := reserveForTest(t, lim2, keyScope2, 100); !d.Allowed {
		t.Errorf("key lease not settled with actual=0: %+v", d)
	}
	if d := reserveForTest(t, lim2, upScope2, 41); d.Allowed {
		t.Error("unmatched upstream lease was refunded by settle")
	}
	st2.refundUnsettled()
	if st2.upstream != nil {
		t.Error("refundUnsettled did not consume the upstream lease")
	}
	if d := reserveForTest(t, lim2, upScope2, 100); !d.Allowed {
		t.Errorf("refundUnsettled did not fully refund upstream: %+v", d)
	}

	// transfer 后兜底不再退回（所有权已交给后台任务）。
	lim3 := ratelimit.NewMemory()
	keyScope3 := tpmScopeForTest("test:key3:tpm")
	keyScope4 := tpmScopeForTest("test:key4:tpm")
	reserveForTest(t, lim3, keyScope3, 60)
	reserveForTest(t, lim3, keyScope4, 60)
	st3 := &rateLimitState{limiter: lim3, reserved: 60}
	st3.key = &rateLimitLease{scopes: []ratelimit.Scope{keyScope3}, reserved: 60}
	st3.transfer()
	st3.refundUnsettled()
	if st3.key == nil {
		t.Error("transferred state lost its key lease")
	}
	if d := reserveForTest(t, lim3, keyScope3, 41); d.Allowed {
		t.Error("refundUnsettled refunded a transferred state")
	}
	st4 := &rateLimitState{limiter: lim3, reserved: 60}
	st4.key = &rateLimitLease{scopes: []ratelimit.Scope{keyScope4}, reserved: 60}
	st4.refundUnsettled()
	if d := reserveForTest(t, lim3, keyScope4, 100); !d.Allowed {
		t.Errorf("refundUnsettled did not fully refund key: %+v", d)
	}
}

func TestRateLimitState_ContextHelpers(t *testing.T) {
	if got := rateLimitStateFromContext(context.Background()); got != nil {
		t.Fatalf("rateLimitStateFromContext(background) = %+v, want nil", got)
	}
	st := &rateLimitState{reserved: 7}
	ctx := withRateLimitState(context.Background(), st)
	if got := rateLimitStateFromContext(ctx); got != st {
		t.Fatalf("rateLimitStateFromContext = %+v, want %+v", got, st)
	}
	if got := st.reserve(); got != 7 {
		t.Errorf("reserve() = %d, want 7", got)
	}
}

func TestFallbackSelection_MinRetryAfter(t *testing.T) {
	sel := &fallbackSelection{}
	if got := sel.effectiveRetryAfter(); got != time.Second {
		t.Fatalf("effectiveRetryAfter(unset) = %v, want 1s", got)
	}
	sel.recordRateLimited(ratelimit.Decision{RetryAfter: 5 * time.Second})
	sel.recordRateLimited(ratelimit.Decision{RetryAfter: 2 * time.Second})
	sel.recordRateLimited(ratelimit.Decision{RetryAfter: 0})
	if !sel.rateLimited || sel.effectiveRetryAfter() != 2*time.Second {
		t.Errorf("fallbackSelection = %+v, want rateLimited with min 2s", sel)
	}
}

func TestWriteRateLimitExceeded(t *testing.T) {
	h := &Handler{}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	w := httptest.NewRecorder()
	h.writeRateLimitExceeded(w, r, "Key rate limit exceeded (rpm)", 0)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "1" {
		t.Fatalf("openai response = %d / Retry-After %q, want 429 / 1", w.Code, w.Header().Get("Retry-After"))
	}
	if !strings.Contains(w.Body.String(), "Key rate limit exceeded (rpm)") ||
		!strings.Contains(w.Body.String(), `"type":"error"`) {
		t.Errorf("openai body = %s", w.Body.String())
	}

	ar := httptest.NewRequest(http.MethodPost, anthropicMessagesPath, nil)
	aw := httptest.NewRecorder()
	h.writeRateLimitExceeded(aw, ar, msgUpstreamRateLimit, 3*time.Second)
	if aw.Code != http.StatusTooManyRequests || aw.Header().Get("Retry-After") != "3" {
		t.Fatalf("anthropic response = %d / Retry-After %q, want 429 / 3", aw.Code, aw.Header().Get("Retry-After"))
	}
	if !strings.Contains(aw.Body.String(), kindRateLimitError) || !strings.Contains(aw.Body.String(), msgUpstreamRateLimit) {
		t.Errorf("anthropic body = %s", aw.Body.String())
	}
}

func TestNextAttemptTarget_SkipsRateLimitedUpstream(t *testing.T) {
	h := &Handler{}
	primary := &model.Resolved{ProviderModelID: 1, RPMLimit: 1}
	backup := &model.Resolved{ProviderModelID: 2}
	chain := fallbackChain{targets: []*model.Resolved{primary, backup}}

	lim := ratelimit.NewMemory()
	if d, err := lim.Reserve(context.Background(), upstreamScopes(primary), 10, time.Now()); err != nil || !d.Allowed {
		t.Fatalf("seed primary rpm bucket = (%+v, %v)", d, err)
	}
	st := &rateLimitState{limiter: lim, reserved: 10}
	ctx := withRateLimitState(context.Background(), st)
	tried := map[uint]bool{}
	sel := &fallbackSelection{}
	got := h.nextAttemptTarget(ctx, chain, tried, sel, 10)
	if got != backup {
		t.Fatalf("nextAttemptTarget = %+v, want backup", got)
	}
	if !tried[1] || !tried[2] {
		t.Errorf("tried = %+v, want both candidates marked", tried)
	}
	if !sel.rateLimited || sel.effectiveRetryAfter() < time.Second {
		t.Errorf("fallbackSelection = %+v, want rateLimited with >=1s", sel)
	}
	if st.upstream == nil || st.upstream.providerModelID != 2 {
		t.Errorf("unlimited backup lease = %+v, want provider 2 (counted, not rate limited)", st.upstream)
	}
	if got := h.nextAttemptTarget(ctx, chain, map[uint]bool{1: true, 2: true}, &fallbackSelection{}, 10); got != nil {
		t.Errorf("nextAttemptTarget(exhausted) = %+v, want nil", got)
	}

	// 有上游桶且未超限时：返回 primary 并记下本次尝试的租约。
	lim2 := ratelimit.NewMemory()
	st2 := &rateLimitState{limiter: lim2, reserved: 10}
	ctx2 := withRateLimitState(context.Background(), st2)
	if got := h.nextAttemptTarget(ctx2, chain, map[uint]bool{}, &fallbackSelection{}, 10); got != primary {
		t.Fatalf("nextAttemptTarget(free) = %+v, want primary", got)
	}
	if st2.upstream == nil || st2.upstream.providerModelID != 1 || st2.upstream.reserved != 10 {
		t.Errorf("upstream lease = %+v, want provider 1 / reserved 10", st2.upstream)
	}
	st2.refundUpstream()
	if st2.upstream != nil {
		t.Error("refundUpstream did not consume the lease")
	}

	// 无限流器时等价于原有 nextFallbackTarget：直接返回链首且不预留。
	if got := h.nextAttemptTarget(context.Background(), chain, map[uint]bool{}, &fallbackSelection{}, 10); got != primary {
		t.Errorf("nextAttemptTarget(no state) = %+v, want primary", got)
	}
}

func TestReserveBackgroundUpstream(t *testing.T) {
	h := &Handler{}
	resolved := &model.Resolved{ProviderModelID: 9, RPMLimit: 1}
	lim := ratelimit.NewMemory()
	if d, err := lim.Reserve(context.Background(), upstreamScopes(resolved), 10, time.Now()); err != nil || !d.Allowed {
		t.Fatalf("seed upstream rpm bucket = (%+v, %v)", d, err)
	}
	st := &rateLimitState{limiter: lim, reserved: 10}
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil).
		WithContext(withRateLimitState(context.Background(), st))
	w := httptest.NewRecorder()
	if h.reserveBackgroundUpstream(w, r, resolved) {
		t.Fatal("reserveBackgroundUpstream(full) = true, want false")
	}
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" ||
		!strings.Contains(w.Body.String(), msgUpstreamRateLimit) {
		t.Errorf("full response = %d / %q / %s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
	if st.upstream != nil {
		t.Error("denied background request must not create an upstream lease")
	}

	// 未占用时放行并挂上游租约。
	lim2 := ratelimit.NewMemory()
	st2 := &rateLimitState{limiter: lim2, reserved: 10}
	r2 := httptest.NewRequest(http.MethodPost, "/v1/responses", nil).
		WithContext(withRateLimitState(context.Background(), st2))
	if !h.reserveBackgroundUpstream(httptest.NewRecorder(), r2, resolved) {
		t.Fatal("reserveBackgroundUpstream(free) = false, want true")
	}
	if st2.upstream == nil || st2.upstream.providerModelID != 9 || st2.upstream.reserved != 10 {
		t.Errorf("background upstream lease = %+v, want provider 9 / reserved 10", st2.upstream)
	}
}

func TestAdmitKeyRateLimit_NilLimiterAndRPMExceeded(t *testing.T) {
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "ratelimit.db"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	key := &model.APIKey{ID: 3, RPMLimit: 1}
	resolved := &model.Resolved{
		ProviderModelID: 9,
		ServiceModelID:  7,
		Candidates:      []model.Candidate{{ProviderModelID: 9, TPMLimit: 0}},
	}
	reqBody := map[string]any{}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	// 未注入限流器也要返回非 nil 状态，供后台/循环读取（各方法 no-op）。
	h := &Handler{store: store}
	st, ok := h.admitKeyRateLimit(httptest.NewRecorder(), r, key, resolved, reqBody, KindChat)
	if !ok || st == nil || st.limiter != nil {
		t.Fatalf("admitKeyRateLimit(no limiter) = (%+v, %v), want non-nil no-op state", st, ok)
	}

	lim := ratelimit.NewMemory()
	h.rateLimiter = lim
	st, ok = h.admitKeyRateLimit(httptest.NewRecorder(), r, key, resolved, reqBody, KindChat)
	if !ok || st == nil || st.key == nil || st.reserve() < 1 {
		t.Fatalf("admitKeyRateLimit(first) = (%+v, %v), want allowed with key lease", st, ok)
	}
	w := httptest.NewRecorder()
	st2, ok := h.admitKeyRateLimit(w, r, key, resolved, reqBody, KindChat)
	if ok || st2 != nil {
		t.Fatalf("admitKeyRateLimit(second) = (%+v, %v), want (nil, false)", st2, ok)
	}
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" ||
		!strings.Contains(w.Body.String(), "Key rate limit exceeded (rpm)") {
		t.Errorf("exceeded response = %d / %q / %s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
}

func TestReserveTokensFor_Embedding(t *testing.T) {
	// 嵌入请求没有输出 token：预留不含默认 1024 输出预留。
	body := map[string]any{"input": []any{"hello world"}}
	if got := reserveTokensFor(KindEmbedding, body); got <= 1 || got >= 100 {
		t.Fatalf("reserveTokensFor(KindEmbedding, batch input) = %d, want small positive (no output reserve)", got)
	}
	if got := reserveTokensFor(KindEmbedding, map[string]any{"input": "hello"}); got != 2 {
		t.Fatalf("reserveTokensFor(KindEmbedding, string input) = %d, want 2", got)
	}
	if got := reserveTokensFor(KindEmbedding, map[string]any{"input": map[string]any{}}); got != 1 {
		t.Fatalf("reserveTokensFor(KindEmbedding, unknown input) = %d, want 1", got)
	}
}
