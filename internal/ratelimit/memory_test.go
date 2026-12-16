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

package ratelimit_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aigate/internal/ratelimit"
)

var fixedNow = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

// newTestMemory 返回一个带自动关闭的进程内限流器。
func newTestMemory(t *testing.T) ratelimit.Limiter {
	t.Helper()
	lim := ratelimit.NewMemory()
	t.Cleanup(func() {
		if err := lim.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return lim
}

// mustReserve 调用 Reserve 并要求不返回错误。
func mustReserve(t *testing.T, lim ratelimit.Limiter, scopes []ratelimit.Scope, tpmTokens int, now time.Time) ratelimit.Decision {
	t.Helper()
	d, err := lim.Reserve(context.Background(), scopes, tpmTokens, now)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	return d
}

// mustSettle 调用 Settle 并要求不返回错误。
func mustSettle(t *testing.T, lim ratelimit.Limiter, scopes []ratelimit.Scope, delta int64) {
	t.Helper()
	if err := lim.Settle(context.Background(), scopes, delta); err != nil {
		t.Fatalf("Settle: %v", err)
	}
}

// mustSnapshot 调用 Snapshot 并要求不返回错误。
func mustSnapshot(t *testing.T, lim ratelimit.Limiter, scopes []ratelimit.Scope, now time.Time) map[string]int64 {
	t.Helper()
	got, err := lim.Snapshot(context.Background(), scopes, now)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return got
}

func TestMemory_RPMFixedWindow(t *testing.T) {
	lim := newTestMemory(t)
	scopes := []ratelimit.Scope{{Kind: ratelimit.RPM, Key: "key:1:rpm", Limit: 2}}

	for i := 1; i <= 2; i++ {
		if d := mustReserve(t, lim, scopes, 0, fixedNow); !d.Allowed {
			t.Fatalf("Reserve #%d: got rejected, want allowed", i)
		}
	}
	d := mustReserve(t, lim, scopes, 0, fixedNow)
	if d.Allowed {
		t.Fatal("Reserve #3: got allowed, want rejected")
	}
	if d.Scope != "key:1:rpm" || d.Kind != ratelimit.RPM || d.Limit != 2 || d.Used != 3 {
		t.Errorf("rejection = %+v, want key:1:rpm / rpm / 2 / 3", d)
	}
	if d.RetryAfter != 60*time.Second {
		t.Errorf("RetryAfter = %v, want 60s", d.RetryAfter)
	}

	if d := mustReserve(t, lim, scopes, 0, fixedNow.Add(ratelimit.Window)); !d.Allowed {
		t.Errorf("Reserve after window rollover: got rejected, want allowed")
	}
}

func TestMemory_TPMReserveAndSettle(t *testing.T) {
	lim := newTestMemory(t)
	scopes := []ratelimit.Scope{{Kind: ratelimit.TPM, Key: "key:1:tpm", Limit: 100, Class: "key"}}

	if d := mustReserve(t, lim, scopes, 60, fixedNow); !d.Allowed {
		t.Fatal("first Reserve(60): got rejected, want allowed")
	}
	// 实际用量 10，退回 50。
	mustSettle(t, lim, ratelimit.TpmScopes(scopes), -50)

	// 以实际为准：10+95=105>100 不放行，不把预留量截顶到上限。
	d := mustReserve(t, lim, scopes, 95, fixedNow)
	if d.Allowed {
		t.Fatal("Reserve(95) after settle: got allowed, want rejected")
	}
	if d.Scope != "key:1:tpm" || d.Class != "key" || d.Kind != ratelimit.TPM || d.Limit != 100 || d.Used != 105 {
		t.Errorf("rejection = %+v, want key:1:tpm / key / tpm / 100 / 105", d)
	}
	if d := mustReserve(t, lim, scopes, 90, fixedNow); !d.Allowed {
		t.Fatal("Reserve(90) after settle: got rejected, want allowed (occupancy was 10)")
	}

	// 结算少补：实际用量高于预留时计数增加。
	mustSettle(t, lim, ratelimit.TpmScopes(scopes), 10)
	if d := mustReserve(t, lim, scopes, 1, fixedNow); d.Allowed {
		t.Error("Reserve(1) after settle(+10): got allowed, want rejected")
	}
}

func TestMemory_MultiScopeAtomicRollback(t *testing.T) {
	lim := newTestMemory(t)
	scopes := []ratelimit.Scope{
		{Kind: ratelimit.RPM, Key: "key:1:rpm", Limit: 5, Class: "key"},
		{Kind: ratelimit.TPM, Key: "key:1:tpm", Limit: 10, Class: "key-model"},
	}

	d := mustReserve(t, lim, scopes, 20, fixedNow)
	if d.Allowed {
		t.Fatal("Reserve with over-limit tpm scope: got allowed, want rejected")
	}
	if d.Scope != "key:1:tpm" || d.Class != "key-model" || d.Kind != ratelimit.TPM || d.Limit != 10 || d.Used != 20 {
		t.Errorf("rejection = %+v, want key:1:tpm / key-model / tpm / 10 / 20", d)
	}
	if d.RetryAfter != 60*time.Second {
		t.Errorf("RetryAfter = %v, want 60s", d.RetryAfter)
	}

	// rpm scope 没有被部分占用，仍有完整的 5 次额度。
	for i := 1; i <= 5; i++ {
		if d := mustReserve(t, lim, scopes[:1], 0, fixedNow); !d.Allowed {
			t.Fatalf("rpm-only Reserve #%d: got rejected, want allowed", i)
		}
	}
	if d := mustReserve(t, lim, scopes[:1], 0, fixedNow); d.Allowed {
		t.Error("rpm-only Reserve #6: got allowed, want rejected (no partial occupancy left)")
	}
}

func TestMemory_SettleClampsAndNoCreate(t *testing.T) {
	lim := newTestMemory(t)
	scopes := []ratelimit.Scope{{Kind: ratelimit.TPM, Key: "key:1:tpm", Limit: 100}}

	// 对从未占用的 key 结算：不报错、不创建桶、不改变后续 Reserve。
	mustSettle(t, lim, ratelimit.TpmScopes(scopes), -100)
	mustSettle(t, lim, ratelimit.TpmScopes(scopes), 0)
	if d := mustReserve(t, lim, scopes, 100, fixedNow); !d.Allowed {
		t.Fatal("Reserve(100) after settle on missing key: got rejected, want allowed")
	}
	if d := mustReserve(t, lim, scopes, 1, fixedNow); d.Allowed {
		t.Error("Reserve(1) at full occupancy: got allowed, want rejected")
	}

	// 负值 clamp 到 0，且不改变窗口起点。
	mustSettle(t, lim, ratelimit.TpmScopes(scopes), -9999)
	if d := mustReserve(t, lim, scopes, 100, fixedNow); !d.Allowed {
		t.Fatal("Reserve(100) after clamp to 0: got rejected, want allowed")
	}
	if d := mustReserve(t, lim, scopes, 1, fixedNow.Add(59*time.Second)); d.Allowed {
		t.Error("Reserve(1) at 59s after settle: got allowed, want rejected (window start unchanged)")
	}
	if d := mustReserve(t, lim, scopes, 1, fixedNow.Add(ratelimit.Window)); !d.Allowed {
		t.Error("Reserve(1) after window rollover: got rejected, want allowed")
	}
}

func TestMemory_EmptyScopesAllowed(t *testing.T) {
	lim := newTestMemory(t)
	if d := mustReserve(t, lim, nil, 60, fixedNow); !d.Allowed {
		t.Errorf("Reserve with no scopes = %+v, want allowed", d)
	}
	mustSettle(t, lim, nil, -60)
}

func TestMemory_ConcurrentReserveNeverExceeds(t *testing.T) {
	lim := newTestMemory(t)
	scopes := []ratelimit.Scope{{Kind: ratelimit.RPM, Key: "key:1:rpm", Limit: 10}}

	const goroutines = 50
	var wg sync.WaitGroup
	var allowed atomic.Int64
	errCh := make(chan error, goroutines)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := lim.Reserve(context.Background(), scopes, 0, fixedNow)
			if err != nil {
				errCh <- err
				return
			}
			if d.Allowed {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent Reserve: %v", err)
	}
	if got := allowed.Load(); got != 10 {
		t.Errorf("allowed = %d, want exactly 10", got)
	}
}

func TestMemory_SnapshotCountsUnlimitedScopes(t *testing.T) {
	lim := newTestMemory(t)
	rpm := ratelimit.Scope{Kind: ratelimit.RPM, Key: "up:9:rpm", Class: "upstream"}
	tpm := ratelimit.Scope{Kind: ratelimit.TPM, Key: "up:9:tpm", Class: "upstream"}
	scopes := []ratelimit.Scope{rpm, tpm}

	for i := 1; i <= 2; i++ {
		if d := mustReserve(t, lim, scopes, 60, fixedNow); !d.Allowed {
			t.Fatalf("Reserve #%d with Limit=0: got rejected, want allowed", i)
		}
	}
	got := mustSnapshot(t, lim, scopes, fixedNow)
	if got[rpm.Key] != 2 || got[tpm.Key] != 120 {
		t.Errorf("Snapshot = %v, want %s=2 %s=120", got, rpm.Key, tpm.Key)
	}

	// Settle 只调整 TPM 桶，Snapshot 读回调整后的值。
	mustSettle(t, lim, ratelimit.TpmScopes(scopes), -100)
	got = mustSnapshot(t, lim, scopes, fixedNow)
	if got[rpm.Key] != 2 || got[tpm.Key] != 20 {
		t.Errorf("Snapshot after Settle = %v, want %s=2 %s=20", got, rpm.Key, tpm.Key)
	}
}

func TestMemory_SnapshotUsesNowAndOmitsMissing(t *testing.T) {
	lim := newTestMemory(t)
	scope := ratelimit.Scope{Kind: ratelimit.RPM, Key: "up:9:rpm", Class: "upstream"}
	missing := ratelimit.Scope{Kind: ratelimit.RPM, Key: "up:404:rpm", Class: "upstream"}

	if d := mustReserve(t, lim, []ratelimit.Scope{scope}, 0, fixedNow); !d.Allowed {
		t.Fatal("Reserve with Limit=0: got rejected, want allowed")
	}
	if got := mustSnapshot(t, lim, []ratelimit.Scope{scope}, fixedNow); got[scope.Key] != 1 {
		t.Errorf("Snapshot in window = %v, want %s=1", got, scope.Key)
	}
	// 缺失的 key 不出现在 map；过期窗口按 now 视为 0（同样不出现）。
	got := mustSnapshot(t, lim, []ratelimit.Scope{missing}, fixedNow)
	if _, ok := got[missing.Key]; ok {
		t.Errorf("Snapshot(missing) = %v, want key omitted", got)
	}
	got = mustSnapshot(t, lim, []ratelimit.Scope{scope, missing}, fixedNow.Add(ratelimit.Window))
	if len(got) != 0 {
		t.Errorf("Snapshot after window = %v, want empty", got)
	}
}
