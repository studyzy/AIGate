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

package tokenvault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	"aigate/internal/crypto"
)

// maxMemoryScopes 是内存实现保留的 scope 总数上限；超过时在写路径上做一次全量过期清理。
const maxMemoryScopes = 4096

// scopeData 是单个 scope 的映射。
type scopeData struct {
	expiresAt time.Time
	// entries 是 id → 原文。
	entries map[string]string
	// types 是 id → 类型名（令牌串需要它才能拼出来）。
	types map[string]string
	// dedupe 是 HMAC → id。
	dedupe map[string]string
}

// memoryStore 是进程内实现；仅在单实例有效，进程重启即丢。
type memoryStore struct {
	mu     sync.Mutex
	scopes map[string]*scopeData
	// dedupeKey 是去重索引的 HMAC 子密钥。
	dedupeKey []byte
}

func newMemoryStore() Store {
	key, err := crypto.DeriveKey(dedupePurpose)
	if err != nil {
		// NewWithClient 已确认主密钥可用，走到这里说明派生本身失败：
		// 宁可禁用也不退化成裸哈希。
		return nil
	}
	return &memoryStore{scopes: make(map[string]*scopeData), dedupeKey: key}
}

// scopeKey 是 scope 的稳定键：哈希覆盖 OwnerID，既避免任意字符/长度问题、
// 不把会话标识明文写进 key，也让不同密钥的同一 session ID 落到不同命名空间。
func scopeKey(s Scope) string {
	sum := sha256.Sum256([]byte(s.OwnerID + ":" + string(s.Kind) + ":" + s.ID))
	return hex.EncodeToString(sum[:16])
}

func (m *memoryStore) Put(ctx context.Context, scope Scope, typ, text string, ttl time.Duration) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !scope.Valid() {
		return "", ErrInvalidScope
	}
	typ = NormalizeType(typ)
	if typ == "" {
		return "", ErrInvalidScope
	}
	if ttl <= 0 {
		return "", ErrInvalidScope
	}
	key := scopeKey(scope)
	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.scopes[key]; !exists && len(m.scopes) >= maxMemoryScopes {
		m.evictExpiredLocked(now)
		// 硬上限：清理后仍满则拒绝新 scope，由调用方降级为不可逆 mask。
		if len(m.scopes) >= maxMemoryScopes {
			return "", ErrScopeFull
		}
	}
	data := m.scopes[key]
	if data == nil || now.After(data.expiresAt) {
		data = &scopeData{
			entries: make(map[string]string),
			types:   make(map[string]string),
			dedupe:  make(map[string]string),
		}
		m.scopes[key] = data
	}
	data.expiresAt = now.Add(ttl)

	field := dedupeField(m.dedupeKey, typ, text)
	if id, ok := data.dedupe[field]; ok {
		if _, alive := data.entries[id]; alive {
			return formatToken(typ, id), nil
		}
	}
	if len(data.entries) >= MaxEntriesPerScope {
		return "", ErrScopeFull
	}
	id, err := newTokenID()
	if err != nil {
		return "", err
	}
	data.entries[id] = text
	data.types[id] = typ
	data.dedupe[field] = id
	return formatToken(typ, id), nil
}

func (m *memoryStore) Snapshot(ctx context.Context, scope Scope, ttl time.Duration) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !scope.Valid() {
		return nil, ErrInvalidScope
	}
	key := scopeKey(scope)
	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()

	data := m.scopes[key]
	if data == nil || now.After(data.expiresAt) {
		delete(m.scopes, key)
		return map[string]string{}, nil
	}
	if ttl > 0 {
		data.expiresAt = now.Add(ttl)
	}
	out := make(map[string]string, len(data.entries))
	for id, text := range data.entries {
		out[formatToken(data.types[id], id)] = text
	}
	return out, nil
}

// evictExpiredLocked 清掉所有已过期的 scope。调用方必须已持锁。
func (m *memoryStore) evictExpiredLocked(now time.Time) {
	for k, v := range m.scopes {
		if now.After(v.expiresAt) {
			delete(m.scopes, k)
		}
	}
}

func (m *memoryStore) Close() error { return nil }
