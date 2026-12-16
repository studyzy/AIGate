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

// 白盒单测：background 任务在 logUsage 之前提前终止时，兜底路径必须忽略 transferred，
// 全额退回密钥与上游两份 TPM 预留（设计 §5.4d 异常终止由兜底路径结算）。

package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"aigate/internal/model"
	"aigate/internal/ratelimit"
)

func TestRateLimitState_BackgroundEarlyReturnForceRefunds(t *testing.T) {
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "rl-background.db"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := &Handler{store: store}
	if err := h.SetResponseBackgroundTimeout(time.Minute); err != nil {
		t.Fatalf("set background timeout: %v", err)
	}

	lim := ratelimit.NewMemory()
	keyScope := ratelimit.Scope{Kind: ratelimit.TPM, Key: "test:bg:key:tpm", Limit: 2000, Class: rateLimitClassKey}
	upScope := ratelimit.Scope{Kind: ratelimit.TPM, Key: "test:bg:up:tpm", Limit: 2000, Class: rateLimitClassUpstream}
	for _, scope := range []ratelimit.Scope{keyScope, upScope} {
		if d := reserveForTest(t, lim, scope, 1025); !d.Allowed {
			t.Fatalf("seed %s = %+v, want allowed", scope.Key, d)
		}
	}
	// 模拟准入 + background 上游占用后交由后台任务结算的状态。
	st := &rateLimitState{limiter: lim, reserved: 1025}
	st.setKey(&rateLimitLease{scopes: []ratelimit.Scope{keyScope}, reserved: 1025})
	st.setUpstream(&rateLimitLease{scopes: []ratelimit.Scope{upScope}, reserved: 1025, providerModelID: 9})
	st.transfer()
	bg := &responsesBackgroundRequest{
		key:       &model.APIKey{ID: 3},
		resolved:  &model.Resolved{ProviderModelID: 9},
		state:     &responsesStatefulInput{},
		respID:    "resp_gone",
		rateLimit: st,
	}

	// 行不存在：闸门二提前返回，根本不发起上游请求、也不经过 logUsage 结算点。
	h.runResponseBackground(bg)

	// 两份预留必须都被退回（整窗 2000 重新可用）；transferred 不该挡住后台兜底。
	for _, scope := range []ratelimit.Scope{keyScope, upScope} {
		if d := reserveForTest(t, lim, scope, 2000); !d.Allowed {
			t.Errorf("bucket %s still holds a reservation: %+v", scope.Key, d)
		}
	}
}

// snapshotForTest 读取用量的只读快照并要求不返回错误。
func snapshotForTest(t *testing.T, lim ratelimit.Limiter, scopes []ratelimit.Scope) map[string]int64 {
	t.Helper()
	got, err := lim.Snapshot(context.Background(), scopes, time.Now())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return got
}

func TestUpstreamUsageScopesAndKeys(t *testing.T) {
	got := upstreamUsageScopes([]uint{9, 12})
	want := []ratelimit.Scope{
		{Kind: ratelimit.RPM, Key: "up:9:rpm", Class: "upstream"},
		{Kind: ratelimit.TPM, Key: "up:9:tpm", Class: "upstream"},
		{Kind: ratelimit.RPM, Key: "up:12:rpm", Class: "upstream"},
		{Kind: ratelimit.TPM, Key: "up:12:tpm", Class: "upstream"},
	}
	if len(got) != len(want) {
		t.Fatalf("upstreamUsageScopes len = %d, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("upstreamUsageScopes[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	if len(upstreamUsageScopes(nil)) != 0 {
		t.Errorf("upstreamUsageScopes(nil) = %+v, want empty", upstreamUsageScopes(nil))
	}
	if upstreamRPMKey(9) != "up:9:rpm" || upstreamTPMKey(9) != "up:9:tpm" {
		t.Errorf("keys = %q / %q, want up:9:rpm / up:9:tpm", upstreamRPMKey(9), upstreamTPMKey(9))
	}
	enf := upstreamScopes(&model.Resolved{ProviderModelID: 9})
	if len(enf) != 2 || enf[0].Key != upstreamRPMKey(9) || enf[1].Key != upstreamTPMKey(9) {
		t.Errorf("enforcement keys = %+v, want same keys as usage scopes", enf)
	}
}

func TestUnlimitedUpstream_NextAttemptTargetCountsWithoutBlocking(t *testing.T) {
	h := &Handler{}
	lim := ratelimit.NewMemory()
	primary := &model.Resolved{ProviderModelID: 5}
	chain := fallbackChain{targets: []*model.Resolved{primary}}
	st := &rateLimitState{limiter: lim, reserved: 10}
	ctx := withRateLimitState(context.Background(), st)

	const attempts = 3
	for i := 1; i <= attempts; i++ {
		if got := h.nextAttemptTarget(ctx, chain, map[uint]bool{}, &fallbackSelection{}, 10); got != primary {
			t.Fatalf("attempt #%d target = %+v, want primary (Limit=0 never blocks)", i, got)
		}
		if st.upstream == nil || len(st.upstream.scopes) != 2 {
			t.Fatalf("attempt #%d lease = %+v, want both upstream scopes recorded", i, st.upstream)
		}
		st.refundUpstream()
	}
	snap := snapshotForTest(t, lim, upstreamUsageScopes([]uint{5}))
	if snap[upstreamRPMKey(5)] != attempts {
		t.Errorf("rpm usage = %d, want %d (unlimited upstream still counted)", snap[upstreamRPMKey(5)], attempts)
	}
	if snap[upstreamTPMKey(5)] != 0 {
		t.Errorf("tpm usage = %d, want 0 after every attempt refunded", snap[upstreamTPMKey(5)])
	}
}

func TestUnlimitedUpstream_BackgroundCountsWithoutBlocking(t *testing.T) {
	h := &Handler{}
	lim := ratelimit.NewMemory()
	resolved := &model.Resolved{ProviderModelID: 7}
	st := &rateLimitState{limiter: lim, reserved: 25}
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil).
		WithContext(withRateLimitState(context.Background(), st))
	if !h.reserveBackgroundUpstream(httptest.NewRecorder(), r, resolved) {
		t.Fatal("reserveBackgroundUpstream(unlimited) = false, want true")
	}
	if st.upstream == nil || st.upstream.providerModelID != 7 {
		t.Fatalf("background lease = %+v, want provider 7", st.upstream)
	}
	snap := snapshotForTest(t, lim, upstreamUsageScopes([]uint{7}))
	if snap[upstreamRPMKey(7)] != 1 || snap[upstreamTPMKey(7)] != 25 {
		t.Errorf("snapshot = %v, want rpm=1 tpm=25", snap)
	}
}
