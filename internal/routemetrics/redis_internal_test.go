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

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newClockRedis 返回 miniredis、注入了可控时钟的 Redis 实现及其自建 client。
func newClockRedis(t *testing.T) (*miniredis.Miniredis, *redisMetrics, *testClock) {
	t.Helper()
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
	clock := &testClock{now: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	r := &redisMetrics{client: client, owned: true, now: clock.Now}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("client.Close: %v", err)
		}
		mr.Close()
	})
	return mr, r, clock
}

// mustRedisGet 读取 miniredis 中的字符串值，要求 key 存在。
func mustRedisGet(t *testing.T, mr *miniredis.Miniredis, key string) string {
	t.Helper()
	got, err := mr.Get(key)
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}
	return got
}

func TestRedisInflightLeaseExpiresAfterLeaseTTL(t *testing.T) {
	mr, r, clock := newClockRedis(t)
	ctx := context.Background()

	r.Begin(ctx, 1)
	r.Begin(ctx, 1)
	if got := r.Snapshot(ctx, []uint{1})[1].Inflight; got != 2 {
		t.Fatalf("inflight = %d, want 2", got)
	}
	if got := mr.TTL(inflightKey(1)); got != inflightKeyTTL {
		t.Fatalf("inflight key TTL = %v, want %v", got, inflightKeyTTL)
	}

	clock.Advance(leaseTTL - time.Nanosecond)
	if got := r.Snapshot(ctx, []uint{1})[1].Inflight; got != 2 {
		t.Fatalf("inflight before lease TTL = %d, want 2", got)
	}
	clock.Advance(time.Nanosecond) // 恰好 10m：租约过期
	if got := r.Snapshot(ctx, []uint{1})[1].Inflight; got != 0 {
		t.Fatalf("inflight at lease TTL = %d, want 0 (expired leases removed)", got)
	}

	// 过期租约不占新 Begin。
	r.Begin(ctx, 1)
	if got := r.Snapshot(ctx, []uint{1})[1].Inflight; got != 1 {
		t.Fatalf("inflight after new begin = %d, want 1", got)
	}
}

func TestRedisLatencyKeyTTL(t *testing.T) {
	mr, r, _ := newClockRedis(t)
	ctx := context.Background()

	r.ObserveLatency(ctx, 3, LatencyTTFT, 10*time.Millisecond)
	r.ObserveLatency(ctx, 3, LatencyTotal, 20*time.Millisecond)
	ttft := latencyKey(3, LatencyTTFT)
	total := latencyKey(3, LatencyTotal)
	if got := mr.TTL(ttft); got != latencyKeyTTL {
		t.Fatalf("ttft key TTL = %v, want %v", got, latencyKeyTTL)
	}
	if got := mr.TTL(total); got != latencyKeyTTL {
		t.Fatalf("total key TTL = %v, want %v", got, latencyKeyTTL)
	}

	mr.FastForward(latencyKeyTTL)
	if mr.Exists(ttft) || mr.Exists(total) {
		t.Fatal("latency keys must expire after 1h")
	}
	if snap := r.Snapshot(ctx, []uint{3})[3]; len(snap.TTFT) != 0 || len(snap.Total) != 0 {
		t.Fatalf("at latency TTL: ttft=%v total=%v, want both expired", snap.TTFT, snap.Total)
	}
}

func TestRedisFailureWindowExpiresAfter60s(t *testing.T) {
	mr, r, clock := newClockRedis(t)
	ctx := context.Background()

	r.Begin(ctx, 5).Finish(OutcomeFailure)
	r.Begin(ctx, 5).Finish(OutcomeFailure)
	if got := mustRedisGet(t, mr, failKey(5)); got != "2" {
		t.Fatalf("fail count = %q, want 2", got)
	}
	if got := mr.TTL(failKey(5)); got != failureWindow {
		t.Fatalf("fail key TTL = %v, want %v", got, failureWindow)
	}
	// 窗口内累计：30s 后再失败一次即触发冷却。
	mr.FastForward(30 * time.Second)
	r.Begin(ctx, 5).Finish(OutcomeFailure)
	if !r.Snapshot(ctx, []uint{5})[5].Cooldown {
		t.Fatal("three failures within one window must open cooldown")
	}
	if mr.Exists(failKey(5)) {
		t.Fatal("fail counter must be reset when cooldown opens")
	}

	// 60s 窗口过期：失败计数 key 消失，下一次失败从 1 重新开始。
	r.Begin(ctx, 6).Finish(OutcomeFailure)
	r.Begin(ctx, 6).Finish(OutcomeFailure)
	clock.Advance(failureWindow)
	mr.FastForward(failureWindow)
	if mr.Exists(failKey(6)) {
		t.Fatal("fail counter must expire after 60s")
	}
	r.Begin(ctx, 6).Finish(OutcomeFailure)
	if got := mustRedisGet(t, mr, failKey(6)); got != "1" {
		t.Fatalf("fail count after window expiry = %q, want 1", got)
	}
	if r.Snapshot(ctx, []uint{6})[6].Cooldown {
		t.Fatal("one failure after window expiry must not open cooldown")
	}
}

func TestRedisCooldownTTLAndReset(t *testing.T) {
	mr, r, _ := newClockRedis(t)
	ctx := context.Background()

	for i := 0; i < failureThreshold; i++ {
		r.Begin(ctx, 7).Finish(OutcomeFailure)
	}
	if got := mr.TTL(coolKey(7)); got != cooldownTTL {
		t.Fatalf("cooldown key TTL = %v, want %v", got, cooldownTTL)
	}
	if !r.Snapshot(ctx, []uint{7})[7].Cooldown {
		t.Fatal("cooldown must be active")
	}
	if mr.Exists(failKey(7)) {
		t.Fatal("fail counter must be deleted when cooldown opens")
	}

	mr.FastForward(cooldownTTL - time.Millisecond)
	if !r.Snapshot(ctx, []uint{7})[7].Cooldown {
		t.Fatal("cooldown before 30s must still be active")
	}
	mr.FastForward(time.Millisecond)
	if r.Snapshot(ctx, []uint{7})[7].Cooldown {
		t.Fatal("cooldown at 30s must be expired")
	}
	// 冷却结束后单次失败不会立刻再次冷却。
	r.Begin(ctx, 7).Finish(OutcomeFailure)
	if r.Snapshot(ctx, []uint{7})[7].Cooldown {
		t.Fatal("failure counter must reset when cooldown opens")
	}
}

func TestRedisSnapshotParsesSamplesAndSkipsMalformed(t *testing.T) {
	_, r, _ := newClockRedis(t)
	ctx := context.Background()

	key := latencyKey(9, LatencyTTFT)
	if err := r.client.RPush(ctx, key, "bad", "42").Err(); err != nil {
		t.Fatalf("RPush: %v", err)
	}
	snap := r.Snapshot(ctx, []uint{9, 10})
	if got := snap[9].TTFT; len(got) != 1 || got[0] != 42 {
		t.Fatalf("ttft = %v, want [42] (malformed sample skipped)", got)
	}
	if state, ok := snap[10]; !ok || state.Inflight != 0 || state.Cooldown || len(state.TTFT) != 0 || len(state.Total) != 0 {
		t.Fatalf("missing id state = %+v (present=%v), want zero state", state, ok)
	}
	if got := r.Snapshot(ctx, nil); len(got) != 0 {
		t.Fatalf("Snapshot(nil) = %v, want empty map", got)
	}
}

func TestRedisFailOpenCooldown(t *testing.T) {
	mr, r, clock := newClockRedis(t)
	ctx := context.Background()

	r.ObserveLatency(ctx, 1, LatencyTTFT, 12*time.Millisecond)
	r.Begin(ctx, 1) // 保持一条在途租约，用于验证恢复后的数据

	mr.Close()

	// Redis 不可用：不 panic、Snapshot 返回空 map、进入 5s 失败冷却。
	if snap := r.Snapshot(ctx, []uint{1}); len(snap) != 0 {
		t.Fatalf("Snapshot len = %d, want 0 after Redis failure", len(snap))
	}
	if r.cooldownUntil.IsZero() || !r.coolingDown() {
		t.Fatalf("cooldownUntil = %v, want set %v after Redis failure", r.cooldownUntil, clock.now.Add(failCooldown))
	}
	if want := clock.now.Add(failCooldown); !r.cooldownUntil.Equal(want) {
		t.Fatalf("cooldownUntil = %v, want %v", r.cooldownUntil, want)
	}

	// 冷却期内不发任何命令：重启 miniredis 后命令计数不变。
	if err := mr.Restart(); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	before := mr.CommandCount()
	a := r.Begin(ctx, 2)
	a.Finish(OutcomeFailure)
	r.ObserveLatency(ctx, 2, LatencyTTFT, time.Millisecond)
	if snap := r.Snapshot(ctx, []uint{1}); len(snap) != 0 {
		t.Fatalf("Snapshot during cooldown len = %d, want 0", len(snap))
	}
	if got := mr.CommandCount(); got != before {
		t.Fatalf("commands during fail cooldown = %d, want %d", got, before)
	}

	// 4.999s 仍在冷却；超过 5s 后恢复。
	clock.Advance(failCooldown - time.Millisecond)
	if !r.coolingDown() {
		t.Fatal("fail cooldown must last 5s")
	}
	clock.Advance(2 * time.Millisecond)
	if r.coolingDown() {
		t.Fatal("fail cooldown must expire after 5s")
	}

	snap := r.Snapshot(ctx, []uint{1})
	if mr.CommandCount() <= before {
		t.Fatal("commands after fail cooldown expiry = 0, want Redis commands resumed")
	}
	if got := snap[1].Inflight; got != 1 {
		t.Fatalf("inflight after recovery = %d, want 1 (pre-outage lease)", got)
	}
	if got := snap[1].TTFT; len(got) != 1 || got[0] != 12 {
		t.Fatalf("ttft after recovery = %v, want [12]", got)
	}
}

func TestRedisTripWarnRateLimited(t *testing.T) {
	mr, r, clock := newClockRedis(t)
	ctx := context.Background()
	mr.Close()

	r.Snapshot(ctx, []uint{1})
	firstWarn := r.lastWarn
	if firstWarn.IsZero() {
		t.Fatal("first Redis failure must record warning time")
	}
	if want := clock.now.Add(failCooldown); !r.cooldownUntil.Equal(want) {
		t.Fatalf("cooldownUntil = %v, want %v", r.cooldownUntil, want)
	}

	clock.Advance(failCooldown) // 5s 后冷却结束，再次失败但不越过 10s 告警间隔
	r.Snapshot(ctx, []uint{1})
	if !r.lastWarn.Equal(firstWarn) {
		t.Fatalf("warn time advanced within %v: %v -> %v", warnInterval, firstWarn, r.lastWarn)
	}
	if want := clock.now.Add(failCooldown); !r.cooldownUntil.Equal(want) {
		t.Fatalf("cooldownUntil after second failure = %v, want %v", r.cooldownUntil, want)
	}

	clock.Advance(failCooldown) // 距首次告警恰好 10s
	r.Snapshot(ctx, []uint{1})
	if !r.lastWarn.Equal(clock.now) {
		t.Fatalf("warn time = %v, want %v after %v", r.lastWarn, clock.now, warnInterval)
	}
}

func TestRedisCallerCancellationDoesNotTripFailOpen(t *testing.T) {
	_, r, _ := newClockRedis(t)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	// 调用方 ctx 已取消：内部超时仍让命令成功执行，且不置位 fail-open 冷却。
	a := r.Begin(canceled, 1)
	if _, ok := a.(*redisAttempt); !ok {
		t.Fatalf("Begin attempt = %T, want *redisAttempt (command must still run)", a)
	}
	r.ObserveLatency(canceled, 1, LatencyTTFT, 7*time.Millisecond)
	snap := r.Snapshot(canceled, []uint{1})
	if state, ok := snap[1]; !ok || state.Inflight != 1 || len(state.TTFT) != 1 || state.TTFT[0] != 7 {
		t.Fatalf("snapshot with canceled caller ctx = %+v (present=%v), want inflight 1 and ttft [7]", state, ok)
	}
	if !r.cooldownUntil.IsZero() || !r.lastWarn.IsZero() || r.coolingDown() {
		t.Fatalf("canceled caller ctx tripped fail-open: cooldownUntil=%v lastWarn=%v", r.cooldownUntil, r.lastWarn)
	}
	a.Finish(OutcomeSuccess)

	// 调用方 deadline 已过期同样不得触发冷却。
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	a2 := r.Begin(expired, 2)
	if _, ok := a2.(*redisAttempt); !ok {
		t.Fatalf("Begin attempt with expired deadline = %T, want *redisAttempt", a2)
	}
	a2.Finish(OutcomeSuccess)
	if !r.cooldownUntil.IsZero() || r.coolingDown() {
		t.Fatalf("expired caller deadline tripped fail-open: cooldownUntil=%v", r.cooldownUntil)
	}

	// 冷却未被置位，下一次正常调用立即生效。
	a3 := r.Begin(context.Background(), 1)
	if _, ok := a3.(*redisAttempt); !ok {
		t.Fatalf("live Begin attempt = %T, want *redisAttempt", a3)
	}
	if got := r.Snapshot(context.Background(), []uint{1})[1].Inflight; got != 1 {
		t.Fatalf("inflight on live call = %d, want 1", got)
	}
	a3.Finish(OutcomeSuccess)
}

func TestRedisFailOpenBeginAndObserveLatencyWithoutCooldown(t *testing.T) {
	t.Run("Begin", func(t *testing.T) {
		mr, r, clock := newClockRedis(t)
		ctx := context.Background()
		mr.Close()

		a := r.Begin(ctx, 1)
		if _, ok := a.(noopAttempt); !ok {
			t.Fatalf("Begin attempt = %T, want noopAttempt when Redis is down", a)
		}
		if want := clock.now.Add(failCooldown); !r.cooldownUntil.Equal(want) {
			t.Fatalf("cooldownUntil = %v, want %v", r.cooldownUntil, want)
		}

		// 空句柄 Finish 与冷却期内的 ObserveLatency 不再发命令。
		if err := mr.Restart(); err != nil {
			t.Fatalf("Restart: %v", err)
		}
		before := mr.CommandCount()
		a.Finish(OutcomeFailure)
		r.ObserveLatency(ctx, 1, LatencyTTFT, time.Millisecond)
		if got := mr.CommandCount(); got != before {
			t.Fatalf("commands after fail-open Begin = %d, want %d", got, before)
		}
	})

	t.Run("ObserveLatency", func(t *testing.T) {
		mr, r, clock := newClockRedis(t)
		ctx := context.Background()
		mr.Close()

		r.ObserveLatency(ctx, 2, LatencyTTFT, 5*time.Millisecond) // 不 panic
		if want := clock.now.Add(failCooldown); !r.cooldownUntil.Equal(want) {
			t.Fatalf("cooldownUntil = %v, want %v", r.cooldownUntil, want)
		}

		if err := mr.Restart(); err != nil {
			t.Fatalf("Restart: %v", err)
		}
		before := mr.CommandCount()
		r.ObserveLatency(ctx, 2, LatencyTTFT, time.Millisecond) // 冷却期内跳过
		if got := mr.CommandCount(); got != before {
			t.Fatalf("commands during fail cooldown = %d, want %d", got, before)
		}
	})
}
