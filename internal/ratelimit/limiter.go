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

// Package ratelimit 提供固定窗口限流引擎：原子占用（Reserve）与结算（Settle）。
// 本包与 HTTP/路由无关，只按调用方构造的 Scope 操作计数桶；密钥整体、密钥模型、
// 上游模型三组独立桶的区分由调用方完成。进程内与 Redis 实现共用同一套接口，
// Redis 实现的 key 一律带 KeyPrefix 前缀。
package ratelimit

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/redis/go-redis/v9"
)

// KeyPrefix 是 Redis 计数键的固定前缀，避免与共享 Redis 中的其它业务冲突。
const KeyPrefix = "aigate:rl:"

// Window 是固定窗口长度。
const Window = 60 * time.Second

// Kind 是计数维度。
type Kind string

const (
	// RPM 按请求数计数（每次占用 1）。
	RPM Kind = "rpm"
	// TPM 按 token 数计数（每次占用预留量）。
	TPM Kind = "tpm"
)

// Scope 是一个计数桶；Key 为不含前缀的桶标识（Redis 实现会加 KeyPrefix 前缀）。
type Scope struct {
	Kind  Kind
	Key   string
	Limit int    // >0 生效
	Class string // 调用方标注的类别，原样回传；见 Decision.Class
}

// Decision 是一次 Reserve 的结论。
type Decision struct {
	Allowed    bool
	Scope      string // 超限时命中的 Scope.Key（不含前缀）
	Class      string // 超限时命中的 Scope.Class
	Kind       Kind   // 命中维度
	Limit      int
	Used       int
	RetryAfter time.Duration // 向上取整到整秒、≥1s 的剩余窗口
}

// Limiter 是限流引擎接口；Reserve 的所有 scope 必须全检查后再原子写入。
type Limiter interface {
	// Reserve 一次检查并占用；now 由调用方注入（内存实现用它推进窗口，Redis 实现忽略）。
	Reserve(ctx context.Context, scopes []Scope, tpmTokens int, now time.Time) (Decision, error)
	// Settle 请求结束后按实际用量调整 TPM 桶；delta 可为负，计数不小于 0。
	Settle(ctx context.Context, scopes []Scope, delta int64) error
	// Snapshot 返回各 scope 当前窗口已用量；不创建/不修改桶，null 窗口视为 0。
	// map 的 key 是 Scope.Key；缺失的 key 按 0 处理（实现可省略或写 0，调用方统一查询）。
	Snapshot(ctx context.Context, scopes []Scope, now time.Time) (map[string]int64, error)
	// Close 释放实现持有的资源。
	Close() error
}

// TpmScopes 过滤出需要结算的 TPM scope，保持原有顺序与字段值。
func TpmScopes(scopes []Scope) []Scope {
	var tpm []Scope
	for _, s := range scopes {
		if s.Kind == TPM {
			tpm = append(tpm, s)
		}
	}
	return tpm
}

// RetryAfter 把剩余窗口向上取整到整秒，且至少 1 秒。
func RetryAfter(remaining time.Duration) time.Duration {
	secs := int64(math.Ceil(remaining.Seconds()))
	if secs < 1 {
		secs = 1
	}
	return time.Duration(secs) * time.Second
}

// New 按 URL 选择实现：空串 → 进程内 + slog.Warn；非空 → Redis 实现。
// ParseURL 失败返回 error；Ping 失败仅 slog.Warn，不阻止启动（fail-open）。
func New(redisURL string) (Limiter, error) {
	if redisURL == "" {
		slog.Warn("redis is not configured; rate limits are enforced per instance only")
		return NewMemory(), nil
	}
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	// 开启后 ctx deadline 才会成为 socket 读写 deadline，Reserve 的 reserveTimeout 方能生效。
	opts.ContextTimeoutEnabled = true
	client := redis.NewClient(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		slog.Warn("redis ping failed; rate limits fail open until redis recovers", "error", err)
	}
	return &redisLimiter{client: client, owned: true}, nil
}

// NewWithClient 用外部提供的 Redis client 构造限流器；Close 不关闭外部 client。
func NewWithClient(client *redis.Client) Limiter {
	return &redisLimiter{client: client}
}
