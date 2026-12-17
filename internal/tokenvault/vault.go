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

// Package tokenvault 存放可逆令牌化的「令牌 → 原文」映射。
//
// 边界：
//   - 本包不 import guardrail / proxy / admin，与 internal/ratelimit 同层次；
//   - 映射值在 Redis 实现里经 crypto.Seal 加密；未配置主密钥时整个包不可用
//     （NewWithClient 返回 nil），调用方必须把 nil 当作「可逆令牌化整体禁用」处理，
//     不存在「明文映射 + 裸哈希去重索引」的中间状态；
//   - 本包只负责存取，不做检测、不做替换。
package tokenvault

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"aigate/internal/crypto"
)

// KeyPrefix 是 Redis key 命名空间，对齐 aigate:rl:。
const KeyPrefix = "aigate:pii:"

// MaxEntriesPerScope 是单个 scope 的条目上限。
//
// 超限时 Put 返回 ErrScopeFull，**不淘汰已有条目**——旧令牌仍可能在当前响应中
// 需要还原，新命中由调用方降级为不可逆 mask。
const MaxEntriesPerScope = 1000

// PutTimeout 是单次 Put 的超时上限，避免 Redis 抖动拖慢请求。
const PutTimeout = 500 * time.Millisecond

// SnapshotTimeout 是单次 Snapshot 的超时上限。
const SnapshotTimeout = 2 * time.Second

// ScopeKind 是映射作用域的种类。
type ScopeKind string

const (
	// ScopeSession 是会话级作用域：同一 session_id 的请求共享映射。
	ScopeSession ScopeKind = "session"
	// ScopeRequest 是请求级作用域：只有本次请求能还原。
	ScopeRequest ScopeKind = "request"
)

// Scope 是一次令牌分配的命名空间。
//
// OwnerID 是虚拟密钥 ID（密钥级隔离），必填：不同密钥即使传同一个 session ID
// 也不共享映射。ID 在 ScopeSession 下是提取到的 session_id，在 ScopeRequest 下是
// RequestID。
type Scope struct {
	Kind    ScopeKind
	OwnerID string
	ID      string
}

// Valid 报告 scope 是否可用于写入。OwnerID 为空（含 "0" 这类无效密钥 ID）时返回
// false，调用方据此降级为不可逆 mask。
func (s Scope) Valid() bool {
	return s.OwnerID != "" && s.OwnerID != "0" && s.ID != "" && (s.Kind == ScopeSession || s.Kind == ScopeRequest)
}

// Store 是映射存储。
type Store interface {
	// Put 为 (typ, text) 分配令牌；同 scope 内相同 (typ, text) 复用同一令牌。
	// ttl 是整个 scope key 的滑动窗口 TTL。任何存储错误都返回 error，调用方降级为
	// 不可逆 mask。
	Put(ctx context.Context, scope Scope, typ, text string, ttl time.Duration) (token string, err error)
	// Snapshot 返回该 scope 当前全部「完整令牌串 → 原文」映射，供响应侧还原。
	// scope 不存在或已过期返回空 map（非 error）；存储错误返回 error，调用方放弃还原。
	Snapshot(ctx context.Context, scope Scope, ttl time.Duration) (map[string]string, error)
	// Close 释放自身资源；Redis 实现不关闭外部传入的 client。
	Close() error
}

// ErrScopeFull 表示该 scope 已达条目上限。
var ErrScopeFull = errors.New("tokenvault: scope is full")

// ErrInvalidScope 表示 scope 不合法（OwnerID 为空或 ID 为空）。
var ErrInvalidScope = errors.New("tokenvault: invalid scope")

// NewWithClient 用共享 Redis client 构造 Store。
//
// 返回 nil 的两种情况（调用方必须把 nil 当作「可逆令牌化整体禁用」）：
//   - 未配置主密钥：映射值无法加密，去重索引也无法用 HMAC，禁用比降级更安全；
//   - 传入的 client 为 nil 时**不会**返回 nil，而是回退到内存实现并告警
//     （单实例语义，进程重启即丢）。
func NewWithClient(c *redis.Client) Store {
	if !crypto.Enabled() {
		slog.Warn("master key is not configured; reversible tokenization is disabled and tokenize rules degrade to irreversible masking")
		return nil
	}
	if c == nil {
		slog.Warn("redis is not configured; reversible tokenization mappings are shared within this instance only")
		return newMemoryStore()
	}
	return newRedisStore(c)
}
