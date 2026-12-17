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
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"aigate/internal/crypto"
)

// putScript 原子完成「查去重索引 → 命中且密文仍在则复用 → 否则写入并刷新 TTL」。
//
// KEYS[1] = scope key
// ARGV[1] = 新令牌 id（Go 侧随机生成）
// ARGV[2] = 密文（crypto.Seal 后的 JSON）
// ARGV[3] = 去重 field（d:<hmac>）
// ARGV[4] = TTL 毫秒
// ARGV[5] = field 总数上限（条目数 * 2，因为每条占 t: 与 d: 两个 field）
//
// 返回复用的或新写入的 id；scope 已满时返回空串（Go 侧转成 ErrScopeFull）。
const putScript = `local key = KEYS[1]
local id = ARGV[1]
local sealed = ARGV[2]
local dedupeField = ARGV[3]
local ttlMs = tonumber(ARGV[4])
local maxFields = tonumber(ARGV[5])

local existing = redis.call('HGET', key, dedupeField)
if existing then
  if redis.call('HEXISTS', key, 't:' .. existing) == 1 then
    redis.call('PEXPIRE', key, ttlMs)
    return existing
  end
end

if redis.call('HLEN', key) >= maxFields then
  return ''
end

redis.call('HSET', key, 't:' .. id, sealed, dedupeField, id)
redis.call('PEXPIRE', key, ttlMs)
return id`

// sealedEntry 是加密前的映射条目。
type sealedEntry struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// redisStore 是多实例共享实现：一个 scope 一个 Hash，EXPIRE 管理 TTL。
type redisStore struct {
	client    *redis.Client
	put       *redis.Script
	dedupeKey []byte
}

func newRedisStore(c *redis.Client) Store {
	key, err := crypto.DeriveKey(dedupePurpose)
	if err != nil {
		// NewWithClient 已确认主密钥可用；派生失败时禁用而不是退化成裸哈希。
		return nil
	}
	return &redisStore{client: c, put: redis.NewScript(putScript), dedupeKey: key}
}

// redisKey 是 scope 的 Redis key：哈希覆盖 OwnerID，既避免任意字符/长度问题、
// 不把会话标识明文写进 key，也让不同密钥的同一 session ID 落到不同命名空间。
func redisKey(s Scope) string {
	return KeyPrefix + string(s.Kind) + ":" + scopeKey(s)
}

func (r *redisStore) Put(ctx context.Context, scope Scope, typ, text string, ttl time.Duration) (string, error) {
	if !scope.Valid() {
		return "", ErrInvalidScope
	}
	typ = NormalizeType(typ)
	if typ == "" || ttl <= 0 {
		return "", ErrInvalidScope
	}
	id, err := newTokenID()
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(sealedEntry{Type: typ, Text: text})
	if err != nil {
		return "", fmt.Errorf("encode vault entry: %w", err)
	}
	sealed, err := crypto.Seal(string(raw))
	if err != nil {
		return "", fmt.Errorf("seal vault entry: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, PutTimeout)
	defer cancel()

	got, err := r.put.Run(ctx, r.client, []string{redisKey(scope)},
		id, sealed, dedupeField(r.dedupeKey, typ, text),
		ttl.Milliseconds(), MaxEntriesPerScope*2).Text()
	if err != nil {
		return "", fmt.Errorf("tokenvault put: %w", err)
	}
	if got == "" {
		return "", ErrScopeFull
	}
	return formatToken(typ, got), nil
}

func (r *redisStore) Snapshot(ctx context.Context, scope Scope, ttl time.Duration) (map[string]string, error) {
	if !scope.Valid() {
		return nil, ErrInvalidScope
	}
	ctx, cancel := context.WithTimeout(ctx, SnapshotTimeout)
	defer cancel()

	key := redisKey(scope)
	fields, err := r.client.HGetAll(ctx, key).Result()
	if err != nil {
		return nil, fmt.Errorf("tokenvault snapshot: %w", err)
	}
	out := make(map[string]string, len(fields)/2)
	for field, sealed := range fields {
		if !strings.HasPrefix(field, "t:") {
			continue // 去重索引不参与还原
		}
		plain, err := crypto.Open(sealed)
		if err != nil {
			return nil, fmt.Errorf("open vault entry: %w", err)
		}
		var entry sealedEntry
		if err := json.Unmarshal([]byte(plain), &entry); err != nil {
			return nil, fmt.Errorf("decode vault entry: %w", err)
		}
		out[formatToken(entry.Type, strings.TrimPrefix(field, "t:"))] = entry.Text
	}
	if len(fields) > 0 && ttl > 0 {
		// 续期失败不影响本次还原：快照已在内存里。
		_ = r.client.PExpire(ctx, key, ttl).Err()
	}
	return out, nil
}

// Close 不关闭外部传入的 client：它由 main 统一管理生命周期。
func (r *redisStore) Close() error { return nil }
