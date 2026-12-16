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
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aigate/internal/ratelimit"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newTestRedis 返回 miniredis 与连接它的 Redis 限流器，并自动关闭。
func newTestRedis(t *testing.T) (*miniredis.Miniredis, ratelimit.Limiter) {
	t.Helper()
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	lim := ratelimit.NewRedis(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() {
		if err := lim.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		mr.Close()
	})
	return mr, lim
}

// mustGet 读取 miniredis 中的计数，要求 key 存在。
func mustGet(t *testing.T, mr *miniredis.Miniredis, key string) string {
	t.Helper()
	got, err := mr.Get(key)
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}
	return got
}

func TestRedis_RPMFixedWindowAndFastForward(t *testing.T) {
	mr, lim := newTestRedis(t)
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
	if d.RetryAfter < time.Second {
		t.Errorf("RetryAfter = %v, want >= 1s", d.RetryAfter)
	}

	// FastForward 只推进 key TTL，不推进 Redis TIME：钉住 TTL 驱动窗口。
	mr.FastForward(60 * time.Second)
	if d := mustReserve(t, lim, scopes, 0, fixedNow); !d.Allowed {
		t.Errorf("Reserve after window rollover: got rejected, want allowed")
	}
}

func TestRedis_MultiScopeAtomicRollback(t *testing.T) {
	mr, lim := newTestRedis(t)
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

	rpmKey := ratelimit.KeyPrefix + "key:1:rpm"
	if got, err := mr.Get(rpmKey); !errors.Is(err, miniredis.ErrKeyNotFound) || got != "" {
		t.Errorf("rpm key after rollback = (%q, %v), want missing", got, err)
	}
	if mr.Exists(rpmKey) || mr.Exists(ratelimit.KeyPrefix+"key:1:tpm") {
		t.Error("partial occupancy left keys behind")
	}
}

func TestRedis_TPMReserveSettleClamps(t *testing.T) {
	mr, lim := newTestRedis(t)
	scopes := []ratelimit.Scope{{Kind: ratelimit.TPM, Key: "key:1:tpm", Limit: 100}}
	key := ratelimit.KeyPrefix + "key:1:tpm"

	if d := mustReserve(t, lim, scopes, 60, fixedNow); !d.Allowed {
		t.Fatal("first Reserve(60): got rejected, want allowed")
	}
	mustSettle(t, lim, ratelimit.TpmScopes(scopes), -50)
	if got := mustGet(t, mr, key); got != "10" {
		t.Errorf("count after Settle(-50) = %q, want 10", got)
	}
	mustSettle(t, lim, ratelimit.TpmScopes(scopes), -9999)
	if got := mustGet(t, mr, key); got != "0" {
		t.Errorf("count after clamp = %q, want 0", got)
	}
	if ttl := mr.TTL(key); ttl <= 0 {
		t.Errorf("TTL after clamp = %v, want > 0 (window start unchanged)", ttl)
	}
}

func TestRedis_SettleOnMissingKeyNoCreate(t *testing.T) {
	mr, lim := newTestRedis(t)
	scopes := []ratelimit.Scope{{Kind: ratelimit.TPM, Key: "key:1:tpm", Limit: 100}}
	key := ratelimit.KeyPrefix + "key:1:tpm"

	mustSettle(t, lim, ratelimit.TpmScopes(scopes), -100)
	if mr.Exists(key) {
		t.Error("Settle on missing key created a bucket")
	}
	if d := mustReserve(t, lim, scopes, 100, fixedNow); !d.Allowed {
		t.Error("Reserve(100) after settle on missing key: got rejected, want allowed")
	}
}

func TestRedis_ConcurrentReserveNeverExceeds(t *testing.T) {
	_, lim := newTestRedis(t)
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

func TestRedis_CommandErrorReturnsError(t *testing.T) {
	mr, lim := newTestRedis(t)
	scopes := []ratelimit.Scope{{Kind: ratelimit.TPM, Key: "key:1:tpm", Limit: 100}}
	mr.Close()

	if _, err := lim.Reserve(context.Background(), scopes, 60, fixedNow); err == nil {
		t.Error("Reserve on closed redis: got nil error, want command error (proxy fail-open)")
	}
	if err := lim.Settle(context.Background(), ratelimit.TpmScopes(scopes), -60); err == nil {
		t.Error("Settle on closed redis: got nil error, want command error")
	}

	// 不发命令的分支在 Redis 不可用时仍应成功。
	if d, err := lim.Reserve(context.Background(), nil, 60, fixedNow); err != nil || !d.Allowed {
		t.Errorf("Reserve with no scopes = (%+v, %v), want (allowed, nil)", d, err)
	}
	if err := lim.Settle(context.Background(), nil, -60); err != nil {
		t.Errorf("Settle with no scopes: %v", err)
	}
	if err := lim.Settle(context.Background(), ratelimit.TpmScopes(scopes), 0); err != nil {
		t.Errorf("Settle with delta=0: %v", err)
	}
}

// TestRedis_ReserveBoundsUnresponsiveRedis 模拟 Redis 网络分区（只收包、不回包）：
// Reserve 必须在有限时间内返回命令错误，由 proxy 侧 fail-open，而不是拖住推理请求。
func TestRedis_ReserveBoundsUnresponsiveRedis(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	// accept 循环在监听关闭时退出；已接受的连接在清理时逐一关闭。
	var mu sync.Mutex
	var conns []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			t.Errorf("ln.Close: %v", err)
		}
		<-done
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			if err := conn.Close(); err != nil {
				t.Errorf("conn.Close: %v", err)
			}
		}
	})

	lim := ratelimit.NewRedis(&redis.Options{Addr: ln.Addr().String()})
	t.Cleanup(func() {
		if err := lim.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	scopes := []ratelimit.Scope{{Kind: ratelimit.RPM, Key: "test:rpm", Limit: 1}}
	start := time.Now()
	_, err = lim.Reserve(context.Background(), scopes, 0, fixedNow)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Reserve on unresponsive redis: got nil error, want command error (proxy fail-open)")
	}
	if elapsed >= 2*time.Second {
		t.Errorf("Reserve took %v, want < 2s (Redis 分区不得拖慢推理请求)", elapsed)
	}
}

func TestNew_EmptyUsesMemory(t *testing.T) {
	lim, err := ratelimit.New("")
	if err != nil {
		t.Fatalf("New(\"\"): %v", err)
	}
	t.Cleanup(func() {
		if err := lim.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	scopes := []ratelimit.Scope{{Kind: ratelimit.RPM, Key: "key:1:rpm", Limit: 1}}
	if d := mustReserve(t, lim, scopes, 0, fixedNow); !d.Allowed {
		t.Errorf("New(\"\") Reserve = %+v, want allowed", d)
	}
	if _, err := ratelimit.New("://bad"); err == nil {
		t.Error("New(\"://bad\"): got nil error, want ParseURL error")
	}
}

func TestNew_RedisURLUsesRedis(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	lim, err := ratelimit.New("redis://" + mr.Addr())
	if err != nil {
		t.Fatalf("New(redisURL): %v", err)
	}
	t.Cleanup(func() {
		if err := lim.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	scopes := []ratelimit.Scope{{Kind: ratelimit.RPM, Key: "key:1:rpm", Limit: 1}}
	if d := mustReserve(t, lim, scopes, 0, fixedNow); !d.Allowed {
		t.Fatalf("Reserve via New(redisURL) = %+v, want allowed", d)
	}
	if got := mustGet(t, mr, ratelimit.KeyPrefix+"key:1:rpm"); got != "1" {
		t.Errorf("count in redis = %q, want 1", got)
	}
}

func TestNew_PingFailureStillReturnsLimiter(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	addr := mr.Addr()
	mr.Close()

	// 启动 ping 失败只告警，仍返回 Redis 实现（由请求侧 fail-open）。
	lim, err := ratelimit.New("redis://" + addr)
	if err != nil {
		t.Fatalf("New with unreachable redis: %v, want nil error", err)
	}
	if lim == nil {
		t.Fatal("New with unreachable redis: got nil limiter")
	}
	if err := lim.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestRedis_SnapshotCountsUnlimitedScopes(t *testing.T) {
	mr, lim := newTestRedis(t)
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

	mustSettle(t, lim, ratelimit.TpmScopes(scopes), -100)
	got = mustSnapshot(t, lim, scopes, fixedNow)
	if got[rpm.Key] != 2 || got[tpm.Key] != 20 {
		t.Errorf("Snapshot after Settle = %v, want %s=2 %s=20", got, rpm.Key, tpm.Key)
	}
	if count := mustGet(t, mr, ratelimit.KeyPrefix+tpm.Key); count != "20" {
		t.Errorf("redis count = %q, want 20", count)
	}
}

func TestRedis_SnapshotReadsWithoutCreatingOrChangingTTL(t *testing.T) {
	mr, lim := newTestRedis(t)
	scope := ratelimit.Scope{Kind: ratelimit.RPM, Key: "up:9:rpm", Class: "upstream"}
	missing := ratelimit.Scope{Kind: ratelimit.RPM, Key: "up:404:rpm", Class: "upstream"}

	if d := mustReserve(t, lim, []ratelimit.Scope{scope}, 0, fixedNow); !d.Allowed {
		t.Fatal("Reserve with Limit=0: got rejected, want allowed")
	}
	key := ratelimit.KeyPrefix + scope.Key
	ttlBefore := mr.TTL(key)
	if ttlBefore <= 0 {
		t.Fatalf("TTL after Reserve = %v, want > 0", ttlBefore)
	}

	got := mustSnapshot(t, lim, []ratelimit.Scope{scope, missing}, fixedNow)
	if got[scope.Key] != 1 {
		t.Errorf("Snapshot = %v, want %s=1", got, scope.Key)
	}
	if _, ok := got[missing.Key]; ok {
		t.Errorf("Snapshot(missing) = %v, want key omitted", got)
	}
	if mr.Exists(ratelimit.KeyPrefix + missing.Key) {
		t.Error("Snapshot created a bucket for a missing scope")
	}
	if ttl := mr.TTL(key); ttl != ttlBefore {
		t.Errorf("TTL after Snapshot = %v, want unchanged %v", ttl, ttlBefore)
	}

	// 窗口过期后 key 消失，Snapshot 视为 0（不出现）。
	mr.FastForward(ratelimit.Window)
	if got := mustSnapshot(t, lim, []ratelimit.Scope{scope}, fixedNow); len(got) != 0 {
		t.Errorf("Snapshot after window = %v, want empty", got)
	}
	if mr.Exists(key) {
		t.Error("Snapshot re-created an expired bucket")
	}
}

func TestRedis_SnapshotEmptyScopesAndCommandError(t *testing.T) {
	_, lim := newTestRedis(t)
	got, err := lim.Snapshot(context.Background(), nil, fixedNow)
	if err != nil || len(got) != 0 {
		t.Errorf("Snapshot(nil) = (%v, %v), want empty map and nil error", got, err)
	}
}

func TestRedis_SnapshotCommandErrorReturnsError(t *testing.T) {
	mr, lim := newTestRedis(t)
	scopes := []ratelimit.Scope{{Kind: ratelimit.RPM, Key: "up:9:rpm", Class: "upstream"}}
	mr.Close()
	if _, err := lim.Snapshot(context.Background(), scopes, fixedNow); err == nil {
		t.Error("Snapshot on closed redis: got nil error, want command error (caller fail-open)")
	}
}

// captureDialer 包装 net.Dialer 并记录拨出的连接，用于观察限流器 Close 是否关闭 client 连接。
func captureDialer(conns *[]net.Conn, mu *sync.Mutex) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err == nil {
			mu.Lock()
			*conns = append(*conns, conn)
			mu.Unlock()
		}
		return conn, err
	}
}

// connClosed 通过带短超时的读判断连接是否已关闭：读超时说明连接仍然打开。
func connClosed(conn net.Conn) bool {
	_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	var buf [1]byte
	_, err := conn.Read(buf[:])
	if err == nil {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return false
	}
	return true
}

func TestNewWithClient_CloseKeepsBorrowedClient(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	var mu sync.Mutex
	var conns []net.Conn
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), Dialer: captureDialer(&conns, &mu)})
	t.Cleanup(func() { _ = client.Close() })

	lim := ratelimit.NewWithClient(client)
	scopes := []ratelimit.Scope{{Kind: ratelimit.RPM, Key: "up:9:rpm", Class: "upstream"}}
	if d := mustReserve(t, lim, scopes, 0, fixedNow); !d.Allowed {
		t.Fatalf("Reserve via NewWithClient = %+v, want allowed", d)
	}
	if got := mustGet(t, mr, ratelimit.KeyPrefix+"up:9:rpm"); got != "1" {
		t.Errorf("count in redis = %q, want 1 (must use the borrowed client)", got)
	}
	if err := lim.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("borrowed client after limiter Close: %v, want usable", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(conns) == 0 {
		t.Fatal("no connection dialed")
	}
	for _, conn := range conns {
		if connClosed(conn) {
			t.Error("borrowed client connection was closed by limiter Close")
		}
	}
}

func TestNewRedis_CloseClosesOwnedClient(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	var mu sync.Mutex
	var conns []net.Conn
	lim := ratelimit.NewRedis(&redis.Options{Addr: mr.Addr(), Dialer: captureDialer(&conns, &mu)})

	scopes := []ratelimit.Scope{{Kind: ratelimit.RPM, Key: "up:9:rpm", Class: "upstream"}}
	if d := mustReserve(t, lim, scopes, 0, fixedNow); !d.Allowed {
		t.Fatalf("Reserve via NewRedis = %+v, want allowed", d)
	}
	if err := lim.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(conns) == 0 {
		t.Fatal("no connection dialed")
	}
	for _, conn := range conns {
		if !connClosed(conn) {
			t.Error("owned client connection still open after limiter Close")
		}
	}
}
