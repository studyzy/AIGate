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
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// New 按 URL 选择实现：空串 → 内存实现；非空 → 自建 Redis client（Ping 2s 超时，失败只告警）。
func New(redisURL string) (Metrics, error) {
	if redisURL == "" {
		return NewMemory(), nil
	}
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	// 开启后 ctx deadline 才会成为 socket 读写 deadline，readTimeout/finishTimeout 方能生效。
	opts.ContextTimeoutEnabled = true
	client := redis.NewClient(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		slog.Warn("redis ping failed; route metrics fail open until redis recovers", "error", err)
	}
	return newRedisMetrics(client, true), nil
}

// NewWithClient 借用外部 Redis client；Close 不关闭它。client 为 nil 时返回内存实现。
// 外部 client 需自行设置 ContextTimeoutEnabled=true（本函数不修改借用 client 的选项），
// 否则 readTimeout/finishTimeout 不会成为 socket 读写 deadline。
func NewWithClient(client *redis.Client) Metrics {
	if client == nil {
		return NewMemory()
	}
	return newRedisMetrics(client, false)
}

// newRedisMetrics 构造 Redis 实现；owned 决定 Close 是否关闭 client。
func newRedisMetrics(client *redis.Client, owned bool) *redisMetrics {
	return &redisMetrics{client: client, owned: owned, now: time.Now}
}
