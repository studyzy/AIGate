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

// Package routemetrics 维护上游模型的运行态指标：在途请求（inflight）、
// 延迟样本（TTFT/Total）与失败冷却。上游 RPM/TPM 只由 internal/ratelimit
// 维护，本包不重复统计；进程内与 Redis 实现共用同一接口，租约、延迟 TTL、
// 失败窗口与冷却时长语义保持一致。
package routemetrics

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"
)

// LatencyKind 是延迟样本的类别。
type LatencyKind string

const (
	// LatencyTTFT 是首个响应片段到达的耗时。
	LatencyTTFT LatencyKind = "ttft"
	// LatencyTotal 是完整请求的总耗时。
	LatencyTotal LatencyKind = "total"
)

// MaxLatencySamples 是每个模型每类延迟保留的样本上限（只保留最新样本）。
const MaxLatencySamples = 50

// Outcome 是一次上游尝试的健康结果分类。
type Outcome int

const (
	// OutcomeSuccess 表示上游成功且响应完整；会清除失败计数与冷却。
	OutcomeSuccess Outcome = iota
	// OutcomeFailure 表示连接/传输错误或可重试的 5xx；计入失败阈值并可能打开冷却。
	OutcomeFailure
	// OutcomeNeutral 表示中性结果（非可重试 4xx、429、客户端取消等）；不改变健康状态。
	OutcomeNeutral
)

// State 是单个上游模型的运行态快照。
type State struct {
	Inflight int     // 当前在途次数
	TTFT     []int64 // TTFT 样本（毫秒，旧→新）
	Total    []int64 // Total 样本（毫秒，旧→新）
	Cooldown bool    // 是否处于失败冷却中
}

// Metrics 是运行态指标存储接口。
type Metrics interface {
	// Snapshot 返回给定上游模型的运行态；缺失的模型返回零值。
	// 返回的 TTFT/Total 为副本，调用方修改不影响内部状态。
	Snapshot(ctx context.Context, providerModelIDs []uint) map[uint]State
	// Begin 记录一次尝试开始（在途 +1）并返回结束句柄。
	Begin(ctx context.Context, providerModelID uint) Attempt
	// ObserveLatency 记录一次延迟样本；负值按 0 处理，只保留最新 MaxLatencySamples 条。
	ObserveLatency(ctx context.Context, providerModelID uint, kind LatencyKind, d time.Duration)
	// Close 释放实现持有的资源。
	Close() error
}

// Attempt 是一次上游尝试的结束句柄。
type Attempt interface {
	// Finish 记录结果并释放本次尝试的在途租约；重复调用幂等。
	Finish(outcome Outcome)
}

const (
	// leaseTTL 是在途租约的存活时间；超时未 Finish 的租约自动失效。
	leaseTTL = 10 * time.Minute
	// inflightKeyTTL 是 Redis 在途集合 key 的过期时间。
	inflightKeyTTL = 20 * time.Minute
	// latencyKeyTTL 是延迟样本 key 的过期时间，按该类别最近一次样本刷新。
	latencyKeyTTL = time.Hour
	// failureWindow 是失败计数窗口：距上次失败达到或超过该时长后计数清零。
	failureWindow = 60 * time.Second
	// failureThreshold 是触发冷却的失败次数。
	failureThreshold = 3
	// cooldownTTL 是触发后的冷却时长。
	cooldownTTL = 30 * time.Second
	// readTimeout 是 Redis 读操作（Snapshot）超时。
	readTimeout = 200 * time.Millisecond
	// finishTimeout 是 Redis 写操作（Finish）超时。
	finishTimeout = 500 * time.Millisecond
	// failCooldown 是 Redis 失败后的 fail-open 冷却时长。
	failCooldown = 5 * time.Second
	// warnInterval 是 Redis 故障告警的限频间隔。
	warnInterval = 10 * time.Second
)

// newLeaseID 生成随机租约 ID。
func newLeaseID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
