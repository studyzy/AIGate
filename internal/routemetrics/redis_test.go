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

package routemetrics_test

import (
	"context"
	"testing"
	"time"

	"aigate/internal/routemetrics"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newTestRedisMetrics 启动 miniredis 并以借用 client 的方式构造 Redis 实现。
func newTestRedisMetrics(t *testing.T) (*miniredis.Miniredis, routemetrics.Metrics) {
	t.Helper()
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
	m := routemetrics.NewWithClient(client)
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if err := client.Close(); err != nil {
			t.Errorf("client.Close: %v", err)
		}
		mr.Close()
	})
	return mr, m
}

func TestRedisInflightLifecycle(t *testing.T) {
	_, m := newTestRedisMetrics(t)
	ctx := context.Background()

	a := m.Begin(ctx, 7)
	snap := m.Snapshot(ctx, []uint{7, 8})
	if got := snap[7].Inflight; got != 1 {
		t.Fatalf("inflight after Begin = %d, want 1", got)
	}
	if state, ok := snap[8]; !ok || state.Inflight != 0 || state.Cooldown || len(state.TTFT) != 0 || len(state.Total) != 0 {
		t.Fatalf("missing id state = %+v (present=%v), want zero state", state, ok)
	}

	a.Finish(routemetrics.OutcomeSuccess)
	a.Finish(routemetrics.OutcomeSuccess) // 幂等
	if got := m.Snapshot(ctx, []uint{7})[7].Inflight; got != 0 {
		t.Fatalf("inflight after Finish = %d, want 0", got)
	}
}

func TestRedisLatencyOrderTrimAndClamp(t *testing.T) {
	_, m := newTestRedisMetrics(t)
	ctx := context.Background()

	m.ObserveLatency(ctx, 1, routemetrics.LatencyTTFT, 30*time.Millisecond)
	m.ObserveLatency(ctx, 1, routemetrics.LatencyTTFT, 20*time.Millisecond)
	m.ObserveLatency(ctx, 1, routemetrics.LatencyTotal, -5*time.Millisecond)
	m.ObserveLatency(ctx, 1, routemetrics.LatencyTotal, 42*time.Millisecond)

	snap := m.Snapshot(ctx, []uint{1})[1]
	if len(snap.TTFT) != 2 || snap.TTFT[0] != 30 || snap.TTFT[1] != 20 {
		t.Errorf("ttft = %v, want old->new [30 20]", snap.TTFT)
	}
	if len(snap.Total) != 2 || snap.Total[0] != 0 || snap.Total[1] != 42 {
		t.Errorf("total = %v, want [0 42] (negative clamped to 0)", snap.Total)
	}

	for i := 1; i <= routemetrics.MaxLatencySamples+10; i++ {
		m.ObserveLatency(ctx, 2, routemetrics.LatencyTTFT, time.Duration(i)*time.Millisecond)
	}
	got := m.Snapshot(ctx, []uint{2})[2].TTFT
	if len(got) != routemetrics.MaxLatencySamples {
		t.Fatalf("ttft len = %d, want %d", len(got), routemetrics.MaxLatencySamples)
	}
	if got[0] != 11 || got[len(got)-1] != 60 {
		t.Fatalf("ttft = first %d last %d, want newest 50 samples [11..60]", got[0], got[len(got)-1])
	}
}

func TestRedisFailureThresholdAndCooldownTTL(t *testing.T) {
	mr, m := newTestRedisMetrics(t)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		m.Begin(ctx, 5).Finish(routemetrics.OutcomeFailure)
	}
	if !m.Snapshot(ctx, []uint{5})[5].Cooldown {
		t.Fatal("three failures must open cooldown")
	}
	// 冷却 key TTL 30s：快进 30s 后自动解除。
	mr.FastForward(30 * time.Second)
	if m.Snapshot(ctx, []uint{5})[5].Cooldown {
		t.Fatal("cooldown at 30s must be expired")
	}

	// 冷却中探测成功会清理冷却（健康状态可被成功请求恢复）。
	for i := 0; i < 3; i++ {
		m.Begin(ctx, 6).Finish(routemetrics.OutcomeFailure)
	}
	if !m.Snapshot(ctx, []uint{6})[6].Cooldown {
		t.Fatal("three failures for id 6 must open cooldown")
	}
	m.Begin(ctx, 6).Finish(routemetrics.OutcomeSuccess)
	if m.Snapshot(ctx, []uint{6})[6].Cooldown {
		t.Fatal("success must clear cooldown")
	}
}

func TestRedisNeutralAndFinishIdempotency(t *testing.T) {
	_, m := newTestRedisMetrics(t)
	ctx := context.Background()

	m.Begin(ctx, 11).Finish(routemetrics.OutcomeNeutral)
	if m.Snapshot(ctx, []uint{11})[11].Cooldown {
		t.Fatal("neutral must not open cooldown")
	}
	m.Begin(ctx, 11).Finish(routemetrics.OutcomeFailure)
	m.Begin(ctx, 11).Finish(routemetrics.OutcomeFailure)
	m.Begin(ctx, 11).Finish(routemetrics.OutcomeNeutral)
	if m.Snapshot(ctx, []uint{11})[11].Cooldown {
		t.Fatal("neutral must not open cooldown")
	}
	m.Begin(ctx, 11).Finish(routemetrics.OutcomeFailure)
	if !m.Snapshot(ctx, []uint{11})[11].Cooldown {
		t.Fatal("third failure after neutral must open cooldown (neutral must not reset count)")
	}

	// 重复 Finish 不重复计数、不误删其它租约。
	first := m.Begin(ctx, 3)
	first.Finish(routemetrics.OutcomeFailure)
	first.Finish(routemetrics.OutcomeFailure)
	m.Begin(ctx, 3).Finish(routemetrics.OutcomeFailure)
	if m.Snapshot(ctx, []uint{3})[3].Cooldown {
		t.Fatal("two real failures must not open cooldown; duplicate Finish was counted")
	}
	m.Begin(ctx, 3).Finish(routemetrics.OutcomeFailure)
	if !m.Snapshot(ctx, []uint{3})[3].Cooldown {
		t.Fatal("three real failures must open cooldown")
	}

	a := m.Begin(ctx, 4)
	b := m.Begin(ctx, 4)
	a.Finish(routemetrics.OutcomeNeutral)
	a.Finish(routemetrics.OutcomeNeutral)
	if snap := m.Snapshot(ctx, []uint{4})[4]; snap.Inflight != 1 {
		t.Fatalf("inflight after duplicate finish = %d, want 1", snap.Inflight)
	}
	b.Finish(routemetrics.OutcomeNeutral)
}

func TestNewWithClientDoesNotCloseBorrowedClient(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("client.Close: %v", err)
		}
	})

	m := routemetrics.NewWithClient(client)
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("borrowed client must stay open after Metrics.Close: %v", err)
	}
}

func TestNewWithClientNilReturnsMemory(t *testing.T) {
	m := routemetrics.NewWithClient(nil)
	if m == nil {
		t.Fatal("NewWithClient(nil) = nil, want memory implementation")
	}
	ctx := context.Background()
	m.Begin(ctx, 1)
	if got := m.Snapshot(ctx, []uint{1})[1].Inflight; got != 1 {
		t.Fatalf("inflight = %d, want 1 (memory implementation)", got)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestNewOwnedClientClosesOnClose(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)

	m, err := routemetrics.New("redis://" + mr.Addr())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	lease := m.Begin(ctx, 1)
	if got := m.Snapshot(ctx, []uint{1})[1].Inflight; got != 1 {
		t.Fatalf("inflight = %d, want 1", got)
	}
	lease.Finish(routemetrics.OutcomeSuccess)
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 自建 client 已关闭：后续操作 fail-open 且不会再有命令发到 Redis。
	before := mr.CommandCount()
	m.Begin(ctx, 1).Finish(routemetrics.OutcomeSuccess)
	m.ObserveLatency(ctx, 1, routemetrics.LatencyTTFT, time.Millisecond)
	if got := mr.CommandCount(); got != before {
		t.Fatalf("commands after Close = %d, want %d (owned client must be closed)", got, before)
	}
}

func TestNewEmptyURLUsesMemory(t *testing.T) {
	m, err := routemetrics.New("")
	if err != nil {
		t.Fatalf(`New("") error = %v, want nil`, err)
	}
	ctx := context.Background()
	a := m.Begin(ctx, 1)
	if got := m.Snapshot(ctx, []uint{1})[1].Inflight; got != 1 {
		t.Fatalf("inflight = %d, want 1", got)
	}
	a.Finish(routemetrics.OutcomeSuccess)
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestNewInvalidURLReturnsError(t *testing.T) {
	if _, err := routemetrics.New("http://127.0.0.1:6379"); err == nil {
		t.Fatal("New(http URL) error = nil, want parse error")
	}
}

func TestNewPingFailureStillReturnsRedisMetrics(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	addr := mr.Addr()
	mr.Close() // Ping 失败：仍返回 Redis 实现并 fail-open

	m, err := routemetrics.New("redis://" + addr)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if m == nil {
		t.Fatal("New = nil, want Redis implementation despite ping failure")
	}
	ctx := context.Background()
	// Redis 实现 fail-open 时返回空 map（内存实现会为请求 id 返回零值条目）。
	if snap := m.Snapshot(ctx, []uint{1}); len(snap) != 0 {
		t.Fatalf("Snapshot len = %d, want 0 (fail-open empty map)", len(snap))
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
