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
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// memoryModelState 是单个上游模型的进程内运行态。
// 字段与 Redis 实现的 key 一一对应：inflight 为租约集合，ttft/total 为延迟样本
// 及其过期时间，failures/lastFailure 为失败窗口计数，coolUntil 为冷却截止时间。
type memoryModelState struct {
	inflight       map[string]time.Time // 租约 ID -> 租约过期时间
	ttft           []int64              // TTFT 样本（毫秒，旧→新）
	total          []int64              // Total 样本（毫秒，旧→新）
	ttftExpiresAt  time.Time
	totalExpiresAt time.Time
	failures       int
	lastFailure    time.Time
	coolUntil      time.Time
}

// memoryMetrics 是进程内实现；仅在单实例内有效。
type memoryMetrics struct {
	mu     sync.Mutex
	models map[uint]*memoryModelState
	seq    atomic.Uint64
	now    func() time.Time
}

// NewMemory 创建进程内运行态指标实现。
func NewMemory() Metrics {
	return &memoryMetrics{
		models: make(map[uint]*memoryModelState),
		now:    time.Now,
	}
}

// stateLocked 返回模型状态，不存在时创建；调用方必须持有 m.mu。
func (m *memoryMetrics) stateLocked(providerModelID uint) *memoryModelState {
	st, ok := m.models[providerModelID]
	if !ok {
		st = &memoryModelState{inflight: make(map[string]time.Time)}
		m.models[providerModelID] = st
	}
	return st
}

// nextLeaseID 生成租约 ID；crypto/rand 失败时 newLeaseID 会退化为固定值，
// 追加进程内自增序号保证同一实现内租约 ID 唯一。
func (m *memoryMetrics) nextLeaseID() string {
	return newLeaseID() + "-" + strconv.FormatUint(m.seq.Add(1), 10)
}

// pruneInflight 删除已过期的租约；调用方必须持有 m.mu。
func pruneInflight(st *memoryModelState, now time.Time) {
	for leaseID, expiresAt := range st.inflight {
		if !now.Before(expiresAt) {
			delete(st.inflight, leaseID)
		}
	}
}

// trimSamples 只保留最新的 MaxLatencySamples 条样本，返回收缩后的 slice。
func trimSamples(samples []int64) []int64 {
	if len(samples) <= MaxLatencySamples {
		return samples
	}
	copy(samples, samples[len(samples)-MaxLatencySamples:])
	return samples[:MaxLatencySamples]
}

// cloneSamples 复制样本，避免返回值与内部 slice 共享底层数组。
func cloneSamples(samples []int64) []int64 {
	if len(samples) == 0 {
		return nil
	}
	return append([]int64(nil), samples...)
}

// Begin 记录一次尝试开始：清理过期租约后写入 10m 租约。
func (m *memoryMetrics) Begin(ctx context.Context, providerModelID uint) Attempt {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	st := m.stateLocked(providerModelID)
	pruneInflight(st, now)
	leaseID := m.nextLeaseID()
	st.inflight[leaseID] = now.Add(leaseTTL)
	return &memoryAttempt{metrics: m, providerModelID: providerModelID, leaseID: leaseID}
}

// ObserveLatency 记录一次延迟样本（毫秒，负值钳制为 0）；
// 同类样本若已过期先被丢弃，避免追加新样本时旧样本复活。
func (m *memoryMetrics) ObserveLatency(ctx context.Context, providerModelID uint, kind LatencyKind, d time.Duration) {
	if kind != LatencyTTFT && kind != LatencyTotal {
		return
	}
	ms := d.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	st := m.stateLocked(providerModelID)
	if kind == LatencyTTFT {
		if !now.Before(st.ttftExpiresAt) {
			st.ttft = nil
		}
		st.ttft = trimSamples(append(st.ttft, ms))
		st.ttftExpiresAt = now.Add(latencyKeyTTL)
		return
	}
	if !now.Before(st.totalExpiresAt) {
		st.total = nil
	}
	st.total = trimSamples(append(st.total, ms))
	st.totalExpiresAt = now.Add(latencyKeyTTL)
}

// Snapshot 返回请求模型的运行态副本；过期的租约与延迟样本被忽略。
func (m *memoryMetrics) Snapshot(ctx context.Context, providerModelIDs []uint) map[uint]State {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	out := make(map[uint]State, len(providerModelIDs))
	for _, id := range providerModelIDs {
		var state State
		if st, ok := m.models[id]; ok {
			pruneInflight(st, now)
			state.Inflight = len(st.inflight)
			if now.Before(st.ttftExpiresAt) {
				state.TTFT = cloneSamples(st.ttft)
			} else if len(st.ttft) > 0 {
				st.ttft = nil
				st.ttftExpiresAt = time.Time{}
			}
			if now.Before(st.totalExpiresAt) {
				state.Total = cloneSamples(st.total)
			} else if len(st.total) > 0 {
				st.total = nil
				st.totalExpiresAt = time.Time{}
			}
			state.Cooldown = now.Before(st.coolUntil)
		}
		out[id] = state
	}
	return out
}

// Close 无资源需要释放。
func (m *memoryMetrics) Close() error {
	return nil
}

// memoryAttempt 是一次尝试的结束句柄。
type memoryAttempt struct {
	metrics         *memoryMetrics
	providerModelID uint
	leaseID         string
	once            sync.Once
}

// Finish 释放租约并按结果更新健康状态；重复调用只生效一次。
func (a *memoryAttempt) Finish(outcome Outcome) {
	a.once.Do(func() {
		a.metrics.finish(a.providerModelID, a.leaseID, outcome)
	})
}

// finish 删除租约并更新失败计数/冷却。
func (m *memoryMetrics) finish(providerModelID uint, leaseID string, outcome Outcome) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	st := m.stateLocked(providerModelID)
	delete(st.inflight, leaseID)
	switch outcome {
	case OutcomeSuccess:
		st.failures = 0
		st.lastFailure = time.Time{}
		st.coolUntil = time.Time{}
	case OutcomeFailure:
		// 恰好 elapsed == failureWindow 时清零，与 Redis 失败计数 key 的 60s TTL 边界一致。
		if st.lastFailure.IsZero() || !now.Before(st.lastFailure.Add(failureWindow)) {
			st.failures = 0
		}
		st.failures++
		st.lastFailure = now
		if st.failures >= failureThreshold {
			st.coolUntil = now.Add(cooldownTTL)
			st.failures = 0
		}
	case OutcomeNeutral:
		// 中性结果只释放租约，不改变失败计数与冷却。
	}
}
