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

package routemetrics

import (
	"context"
	"testing"
	"time"
)

// testClock 是可手动推进的测试时钟。
type testClock struct {
	now time.Time
}

func (c *testClock) Now() time.Time { return c.now }

func (c *testClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

// newClockMemory 返回注入了可控时钟的进程内实现。
func newClockMemory(t *testing.T) (*memoryMetrics, *testClock) {
	t.Helper()
	clock := &testClock{now: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	m := NewMemory().(*memoryMetrics)
	m.now = clock.Now
	return m, clock
}

func TestMemoryInflightLeaseExpiresAfterLeaseTTL(t *testing.T) {
	m, clock := newClockMemory(t)
	ctx := context.Background()

	m.Begin(ctx, 1)
	m.Begin(ctx, 1)
	if got := m.Snapshot(ctx, []uint{1})[1].Inflight; got != 2 {
		t.Fatalf("inflight = %d, want 2", got)
	}

	clock.Advance(leaseTTL - time.Nanosecond)
	if got := m.Snapshot(ctx, []uint{1})[1].Inflight; got != 2 {
		t.Fatalf("inflight before lease TTL = %d, want 2", got)
	}
	clock.Advance(time.Nanosecond) // 恰好 10m：租约过期
	if got := m.Snapshot(ctx, []uint{1})[1].Inflight; got != 0 {
		t.Fatalf("inflight at lease TTL = %d, want 0 (expired leases ignored)", got)
	}

	// 过期租约不应占用新的 Begin。
	m.Begin(ctx, 1)
	if got := m.Snapshot(ctx, []uint{1})[1].Inflight; got != 1 {
		t.Fatalf("inflight after new begin = %d, want 1", got)
	}
}

func TestMemoryInflightLeasesExpireIndividually(t *testing.T) {
	m, clock := newClockMemory(t)
	ctx := context.Background()

	m.Begin(ctx, 2)
	clock.Advance(leaseTTL / 2)
	m.Begin(ctx, 2)
	clock.Advance(leaseTTL / 2) // 第一条过期，第二条还有 5m
	if got := m.Snapshot(ctx, []uint{2})[2].Inflight; got != 1 {
		t.Fatalf("inflight = %d, want 1 (only first lease expired)", got)
	}
}

func TestMemoryLatencyTTLExpiresPerKind(t *testing.T) {
	m, clock := newClockMemory(t)
	ctx := context.Background()

	m.ObserveLatency(ctx, 3, LatencyTTFT, 10*time.Millisecond)
	m.ObserveLatency(ctx, 3, LatencyTotal, 20*time.Millisecond)
	clock.Advance(latencyKeyTTL)
	snap := m.Snapshot(ctx, []uint{3})[3]
	if len(snap.TTFT) != 0 || len(snap.Total) != 0 {
		t.Fatalf("at latency TTL: ttft=%v total=%v, want both expired", snap.TTFT, snap.Total)
	}

	// 每类延迟的过期时间按各自最近一次样本刷新：Total 1h 后过期，TTFT 因中途刷新仍保留。
	m.ObserveLatency(ctx, 4, LatencyTTFT, 10*time.Millisecond)
	m.ObserveLatency(ctx, 4, LatencyTotal, 20*time.Millisecond)
	clock.Advance(latencyKeyTTL / 2)
	m.ObserveLatency(ctx, 4, LatencyTTFT, 30*time.Millisecond)
	clock.Advance(latencyKeyTTL/2 + time.Second)
	snap = m.Snapshot(ctx, []uint{4})[4]
	if len(snap.Total) != 0 {
		t.Errorf("total = %v, want expired", snap.Total)
	}
	if len(snap.TTFT) != 2 || snap.TTFT[0] != 10 || snap.TTFT[1] != 30 {
		t.Errorf("ttft = %v, want [10 30] (TTL refreshed by second sample)", snap.TTFT)
	}

	// 过期后追加新样本不得让旧样本复活。
	clock.Advance(latencyKeyTTL)
	m.ObserveLatency(ctx, 4, LatencyTTFT, 40*time.Millisecond)
	if got := m.Snapshot(ctx, []uint{4})[4].TTFT; len(got) != 1 || got[0] != 40 {
		t.Errorf("ttft after expired append = %v, want [40] (old samples must not resurrect)", got)
	}
}

func TestMemoryFailureWindowExpiresAfter60s(t *testing.T) {
	m, clock := newClockMemory(t)
	ctx := context.Background()

	m.Begin(ctx, 5).Finish(OutcomeFailure)
	m.Begin(ctx, 5).Finish(OutcomeFailure)
	clock.Advance(failureWindow + time.Second)
	m.Begin(ctx, 5).Finish(OutcomeFailure)
	if m.Snapshot(ctx, []uint{5})[5].Cooldown {
		t.Fatal("failure after 60s window must reset count; one failure must not open cooldown")
	}
	m.Begin(ctx, 5).Finish(OutcomeFailure)
	m.Begin(ctx, 5).Finish(OutcomeFailure)
	if !m.Snapshot(ctx, []uint{5})[5].Cooldown {
		t.Fatal("three failures within one window must open cooldown")
	}

	// 窗口按距上次失败的时长滑动：每次间隔都在窗口内则持续累计。
	m.Begin(ctx, 6).Finish(OutcomeFailure)
	clock.Advance(failureWindow - time.Second)
	m.Begin(ctx, 6).Finish(OutcomeFailure)
	clock.Advance(time.Second) // 距上次失败 1s，仍累积
	m.Begin(ctx, 6).Finish(OutcomeFailure)
	if !m.Snapshot(ctx, []uint{6})[6].Cooldown {
		t.Fatal("failures within window must accumulate")
	}
}

func TestMemoryFailureWindowBoundaryAtExactly60s(t *testing.T) {
	m, clock := newClockMemory(t)
	ctx := context.Background()

	// 恰好 60s：Redis 的失败计数 key 已过期（SET EX 60），内存实现必须同样清零。
	m.Begin(ctx, 8).Finish(OutcomeFailure)
	m.Begin(ctx, 8).Finish(OutcomeFailure)
	clock.Advance(failureWindow)
	m.Begin(ctx, 8).Finish(OutcomeFailure)
	if m.Snapshot(ctx, []uint{8})[8].Cooldown {
		t.Fatal("at exactly failureWindow the count must reset (matches Redis key expiry)")
	}

	// 窗口内仍有 1ns 余量时继续累计到阈值。
	m.Begin(ctx, 9).Finish(OutcomeFailure)
	m.Begin(ctx, 9).Finish(OutcomeFailure)
	clock.Advance(failureWindow - time.Nanosecond)
	m.Begin(ctx, 9).Finish(OutcomeFailure)
	if !m.Snapshot(ctx, []uint{9})[9].Cooldown {
		t.Fatal("just inside failureWindow failures must accumulate to cooldown")
	}
}

func TestMemoryCooldownExpiresAfter30s(t *testing.T) {
	m, clock := newClockMemory(t)
	ctx := context.Background()

	for i := 0; i < failureThreshold; i++ {
		m.Begin(ctx, 7).Finish(OutcomeFailure)
	}
	clock.Advance(cooldownTTL - time.Nanosecond)
	if !m.Snapshot(ctx, []uint{7})[7].Cooldown {
		t.Fatal("cooldown before 30s must still be active")
	}
	clock.Advance(time.Nanosecond)
	if m.Snapshot(ctx, []uint{7})[7].Cooldown {
		t.Fatal("cooldown at 30s must be expired")
	}

	// 触发冷却时失败计数归零：冷却结束后单次失败不会立刻再次冷却。
	m.Begin(ctx, 7).Finish(OutcomeFailure)
	if m.Snapshot(ctx, []uint{7})[7].Cooldown {
		t.Fatal("failure counter must reset when cooldown opens")
	}
}
