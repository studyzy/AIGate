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
)

func TestMemoryInflightAndLatency(t *testing.T) {
	m := routemetrics.NewMemory()
	defer m.Close()
	ctx := context.Background()
	a := m.Begin(ctx, 7)
	if snap := m.Snapshot(ctx, []uint{7, 8})[7]; snap.Inflight != 1 || snap.Cooldown {
		t.Fatalf("after begin = %+v", snap)
	}
	a.Finish(routemetrics.OutcomeSuccess)
	a.Finish(routemetrics.OutcomeSuccess) // 幂等
	if snap := m.Snapshot(ctx, []uint{7})[7]; snap.Inflight != 0 {
		t.Fatalf("after finish = %+v", snap)
	}
	m.ObserveLatency(ctx, 7, routemetrics.LatencyTTFT, 30*time.Millisecond)
	m.ObserveLatency(ctx, 7, routemetrics.LatencyTTFT, 20*time.Millisecond)
	got := m.Snapshot(ctx, []uint{7})[7].TTFT
	if len(got) != 2 || got[0] != 30 || got[1] != 20 {
		t.Fatalf("ttft = %v, want old->new [30 20]", got)
	}
}

func TestMemoryFailureThresholdAndCooldown(t *testing.T) {
	m := routemetrics.NewMemory()
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		a := m.Begin(ctx, 5)
		a.Finish(routemetrics.OutcomeFailure)
	}
	if snap := m.Snapshot(ctx, []uint{5})[5]; !snap.Cooldown {
		t.Fatalf("after 3 failures = %+v, want cooldown", snap)
	}
	// Neutral 不影响计数；Success 清理冷却（冷却中也能被外部探测成功清理）。
	m.Begin(ctx, 6).Finish(routemetrics.OutcomeNeutral)
	if snap := m.Snapshot(ctx, []uint{6})[6]; snap.Cooldown {
		t.Fatalf("neutral must not open cooldown: %+v", snap)
	}
	m.Begin(ctx, 5).Finish(routemetrics.OutcomeSuccess)
	if snap := m.Snapshot(ctx, []uint{5})[5]; snap.Cooldown {
		t.Fatalf("success must clear cooldown: %+v", snap)
	}
}

func TestMemoryObserveLatencyTrimsToNewestAndSeparatesKinds(t *testing.T) {
	m := routemetrics.NewMemory()
	defer m.Close()
	ctx := context.Background()

	for i := 1; i <= routemetrics.MaxLatencySamples+10; i++ {
		m.ObserveLatency(ctx, 1, routemetrics.LatencyTTFT, time.Duration(i)*time.Millisecond)
	}
	m.ObserveLatency(ctx, 1, routemetrics.LatencyTotal, -5*time.Millisecond) // 负值钳制为 0
	m.ObserveLatency(ctx, 1, routemetrics.LatencyTotal, 42*time.Millisecond)

	snap := m.Snapshot(ctx, []uint{1})[1]
	if len(snap.TTFT) != routemetrics.MaxLatencySamples {
		t.Fatalf("ttft len = %d, want %d", len(snap.TTFT), routemetrics.MaxLatencySamples)
	}
	if snap.TTFT[0] != 11 || snap.TTFT[1] != 12 || snap.TTFT[len(snap.TTFT)-1] != 60 {
		t.Errorf("ttft = first %d second %d last %d, want newest 50 samples [11..60]", snap.TTFT[0], snap.TTFT[1], snap.TTFT[len(snap.TTFT)-1])
	}
	if len(snap.Total) != 2 || snap.Total[0] != 0 || snap.Total[1] != 42 {
		t.Errorf("total = %v, want [0 42] (negative clamped to 0, order old->new)", snap.Total)
	}
}

func TestMemorySnapshotCopyIsolationAndMissingIDs(t *testing.T) {
	m := routemetrics.NewMemory()
	defer m.Close()
	ctx := context.Background()
	m.ObserveLatency(ctx, 9, routemetrics.LatencyTTFT, 10*time.Millisecond)
	m.ObserveLatency(ctx, 9, routemetrics.LatencyTotal, 20*time.Millisecond)

	first := m.Snapshot(ctx, []uint{9, 10})
	missing, ok := first[10]
	if !ok {
		t.Fatal("Snapshot must include requested missing id with zero state")
	}
	if missing.Inflight != 0 || missing.Cooldown || len(missing.TTFT) != 0 || len(missing.Total) != 0 {
		t.Fatalf("missing id state = %+v, want zero state", missing)
	}

	first[9].TTFT[0] = 999
	first[9].Total[0] = 888
	if got := m.Snapshot(ctx, []uint{9})[9]; got.TTFT[0] != 10 || got.Total[0] != 20 {
		t.Fatalf("Snapshot shares slice backing with internal state: ttft=%v total=%v", got.TTFT, got.Total)
	}

	second := m.Snapshot(ctx, []uint{9})[9]
	second.TTFT[0] = 777
	if got := m.Snapshot(ctx, []uint{9})[9]; got.TTFT[0] != 10 {
		t.Fatalf("consecutive Snapshots share slice backing: %v", got.TTFT)
	}
}

func TestMemoryFinishIsIdempotentForHealth(t *testing.T) {
	m := routemetrics.NewMemory()
	defer m.Close()
	ctx := context.Background()

	first := m.Begin(ctx, 3)
	first.Finish(routemetrics.OutcomeFailure)
	first.Finish(routemetrics.OutcomeFailure) // 幂等：不得重复计数

	second := m.Begin(ctx, 3)
	second.Finish(routemetrics.OutcomeFailure)
	if m.Snapshot(ctx, []uint{3})[3].Cooldown {
		t.Fatal("two real failures must not open cooldown; duplicate Finish was counted")
	}
	third := m.Begin(ctx, 3)
	third.Finish(routemetrics.OutcomeFailure)
	if !m.Snapshot(ctx, []uint{3})[3].Cooldown {
		t.Fatal("three real failures must open cooldown")
	}

	// 重复 Finish 不重复释放别的租约。
	a := m.Begin(ctx, 4)
	b := m.Begin(ctx, 4)
	a.Finish(routemetrics.OutcomeNeutral)
	a.Finish(routemetrics.OutcomeNeutral)
	if snap := m.Snapshot(ctx, []uint{4})[4]; snap.Inflight != 1 {
		t.Fatalf("inflight after duplicate finish = %d, want 1", snap.Inflight)
	}
	b.Finish(routemetrics.OutcomeNeutral)
}

func TestMemoryNeutralAndSuccessHealthSemantics(t *testing.T) {
	m := routemetrics.NewMemory()
	defer m.Close()
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		m.Begin(ctx, 11).Finish(routemetrics.OutcomeFailure)
	}
	m.Begin(ctx, 11).Finish(routemetrics.OutcomeNeutral)
	if m.Snapshot(ctx, []uint{11})[11].Cooldown {
		t.Fatal("neutral must not open cooldown")
	}
	// Neutral 没有清零失败计数：再来一次失败即可达到阈值。
	m.Begin(ctx, 11).Finish(routemetrics.OutcomeFailure)
	if !m.Snapshot(ctx, []uint{11})[11].Cooldown {
		t.Fatal("third failure after neutral must open cooldown (neutral must not reset count)")
	}

	// Success 清除失败计数：两次失败 → 成功 → 一次失败仍不冷却。
	for i := 0; i < 2; i++ {
		m.Begin(ctx, 12).Finish(routemetrics.OutcomeFailure)
	}
	m.Begin(ctx, 12).Finish(routemetrics.OutcomeSuccess)
	m.Begin(ctx, 12).Finish(routemetrics.OutcomeFailure)
	if m.Snapshot(ctx, []uint{12})[12].Cooldown {
		t.Fatal("success must reset failure count; one failure after reset must not open cooldown")
	}
}

func TestMemoryCloseNoError(t *testing.T) {
	m := routemetrics.NewMemory()
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
