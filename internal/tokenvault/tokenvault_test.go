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

package tokenvault_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"aigate/internal/crypto"
	"aigate/internal/tokenvault"
)

// testKey 是 64 位 hex 主密钥。
const testKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

var tokenRe = regexp.MustCompile(`^\[\[AIGATE_PII:[A-Z0-9_]{1,32}:[0-9a-f]{16}\]\]$`)

func configure(t *testing.T) {
	t.Helper()
	if err := crypto.Configure(testKey); err != nil {
		t.Fatalf("crypto.Configure: %v", err)
	}
	t.Cleanup(func() { _ = crypto.Configure("") })
}

func sessionScope(owner, id string) tokenvault.Scope {
	return tokenvault.Scope{Kind: tokenvault.ScopeSession, OwnerID: owner, ID: id}
}

func TestNewWithClientRequiresMasterKey(t *testing.T) {
	if err := crypto.Configure(""); err != nil {
		t.Fatalf("Configure(\"\"): %v", err)
	}
	if got := tokenvault.NewWithClient(nil); got != nil {
		t.Fatal("未配置主密钥时必须返回 nil（可逆令牌化整体禁用）")
	}
}

func TestNewWithClientFallsBackToMemory(t *testing.T) {
	configure(t)
	if got := tokenvault.NewWithClient(nil); got == nil {
		t.Fatal("配置主密钥但无 Redis 时应返回内存实现")
	}
}

func TestNormalizeType(t *testing.T) {
	cases := map[string]string{
		"email_address": "EMAIL_ADDRESS",
		"  us-ssn  ":    "USSSN",
		"EMP id":        "EMPID",
		"":              "",
		"***":           "",
	}
	for in, want := range cases {
		if got := tokenvault.NormalizeType(in); got != want {
			t.Fatalf("NormalizeType(%q) = %q, want %q", in, got, want)
		}
	}
	if got := tokenvault.NormalizeType(strings.Repeat("A", 64)); len(got) != 32 {
		t.Fatalf("长类型名未截断到 32: %d", len(got))
	}
}

func TestScopeValid(t *testing.T) {
	if !(tokenvault.Scope{Kind: tokenvault.ScopeSession, OwnerID: "7", ID: "s"}).Valid() {
		t.Fatal("合法 scope 应通过")
	}
	bad := []tokenvault.Scope{
		{Kind: tokenvault.ScopeSession, OwnerID: "", ID: "s"},
		{Kind: tokenvault.ScopeSession, OwnerID: "0", ID: "s"},
		{Kind: tokenvault.ScopeSession, OwnerID: "7", ID: ""},
		{Kind: "other", OwnerID: "7", ID: "s"},
	}
	for _, s := range bad {
		if s.Valid() {
			t.Fatalf("scope %+v 应判为非法", s)
		}
	}
}

// storeCases 覆盖内存与 Redis 两种实现共有的行为。
func storeCases(t *testing.T) map[string]tokenvault.Store {
	t.Helper()
	configure(t)
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return map[string]tokenvault.Store{
		"memory": tokenvault.NewWithClient(nil),
		"redis":  tokenvault.NewWithClient(client),
	}
}

func TestStorePutSnapshot(t *testing.T) {
	for name, store := range storeCases(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			scope := sessionScope("7", "sess-1")
			tok, err := store.Put(ctx, scope, "email_address", "a@b.com", time.Minute)
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			if !tokenRe.MatchString(tok) {
				t.Fatalf("令牌格式不合法: %q", tok)
			}
			snap, err := store.Snapshot(ctx, scope, time.Minute)
			if err != nil {
				t.Fatalf("Snapshot: %v", err)
			}
			if snap[tok] != "a@b.com" {
				t.Fatalf("快照不含原文: %+v", snap)
			}
		})
	}
}

func TestStoreDedupe(t *testing.T) {
	for name, store := range storeCases(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			scope := sessionScope("7", "sess-1")
			first, err := store.Put(ctx, scope, "email_address", "a@b.com", time.Minute)
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			second, err := store.Put(ctx, scope, "email_address", "a@b.com", time.Minute)
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			if first != second {
				t.Fatalf("同 scope 同 (type,text) 应复用令牌: %q vs %q", first, second)
			}
			// 不同类型或不同原文必须拿到不同令牌。
			other, err := store.Put(ctx, scope, "phone", "a@b.com", time.Minute)
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			if other == first {
				t.Fatal("不同类型应拿到不同令牌")
			}
		})
	}
}

func TestStoreScopeIsolation(t *testing.T) {
	for name, store := range storeCases(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			tok, err := store.Put(ctx, sessionScope("7", "sess-1"), "email_address", "a@b.com", time.Minute)
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			// 同一 session ID、不同密钥：必须互不可见（密钥级隔离）。
			snap, err := store.Snapshot(ctx, sessionScope("8", "sess-1"), time.Minute)
			if err != nil {
				t.Fatalf("Snapshot: %v", err)
			}
			if len(snap) != 0 {
				t.Fatalf("跨密钥泄漏: %+v", snap)
			}
			// 不同 session ID 同样隔离。
			snap, err = store.Snapshot(ctx, sessionScope("7", "sess-2"), time.Minute)
			if err != nil {
				t.Fatalf("Snapshot: %v", err)
			}
			if len(snap) != 0 {
				t.Fatalf("跨 session 泄漏: %+v", snap)
			}
			_ = tok
		})
	}
}

func TestStoreInvalidScope(t *testing.T) {
	for name, store := range storeCases(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if _, err := store.Put(ctx, sessionScope("0", "s"), "email_address", "a@b.com", time.Minute); !errors.Is(err, tokenvault.ErrInvalidScope) {
				t.Fatalf("OwnerID=0 应返回 ErrInvalidScope, got %v", err)
			}
			if _, err := store.Put(ctx, sessionScope("7", "s"), "***", "a@b.com", time.Minute); !errors.Is(err, tokenvault.ErrInvalidScope) {
				t.Fatalf("空类型名应返回 ErrInvalidScope, got %v", err)
			}
			if _, err := store.Put(ctx, sessionScope("7", "s"), "email_address", "a@b.com", 0); !errors.Is(err, tokenvault.ErrInvalidScope) {
				t.Fatalf("TTL<=0 应返回 ErrInvalidScope, got %v", err)
			}
		})
	}
}

func TestMemoryScopeFull(t *testing.T) {
	configure(t)
	store := tokenvault.NewWithClient(nil)
	ctx := context.Background()
	scope := sessionScope("7", "sess-1")
	for i := 0; i < tokenvault.MaxEntriesPerScope; i++ {
		if _, err := store.Put(ctx, scope, "email_address", string(rune('a'+i%26))+string(rune('a'+i/26))+"-x@y.com", time.Minute); err != nil {
			t.Fatalf("Put #%d: %v", i, err)
		}
	}
	if _, err := store.Put(ctx, scope, "email_address", "overflow@x.com", time.Minute); !errors.Is(err, tokenvault.ErrScopeFull) {
		t.Fatalf("超限应返回 ErrScopeFull, got %v", err)
	}
	// 不淘汰已有条目：旧令牌仍可还原。
	snap, err := store.Snapshot(ctx, scope, time.Minute)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap) != tokenvault.MaxEntriesPerScope {
		t.Fatalf("超限后条目数 = %d, want %d", len(snap), tokenvault.MaxEntriesPerScope)
	}
}

func TestMemoryTTLEviction(t *testing.T) {
	configure(t)
	store := tokenvault.NewWithClient(nil)
	ctx := context.Background()
	scope := sessionScope("7", "sess-1")
	if _, err := store.Put(ctx, scope, "email_address", "a@b.com", time.Nanosecond); err != nil {
		t.Fatalf("Put: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	snap, err := store.Snapshot(ctx, scope, time.Minute)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap) != 0 {
		t.Fatalf("过期 scope 应返回空 map, got %+v", snap)
	}
}

// TestRedisValuesAreSealed Redis 里的映射值不得出现原文。
func TestRedisValuesAreSealed(t *testing.T) {
	configure(t)
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := tokenvault.NewWithClient(client)

	ctx := context.Background()
	if _, err := store.Put(ctx, sessionScope("7", "sess-1"), "email_address", "secret@example.com", time.Minute); err != nil {
		t.Fatalf("Put: %v", err)
	}
	for _, key := range mr.Keys() {
		values, err := client.HGetAll(ctx, key).Result()
		if err != nil {
			t.Fatalf("HGetAll(%q): %v", key, err)
		}
		for field, value := range values {
			if strings.Contains(value, "secret@example.com") {
				t.Fatalf("Redis 中出现原文（key=%s field=%s）", key, field)
			}
			// 只有 t: 存密文；d: 存令牌 id（不含原文），不要求加密。
			if strings.HasPrefix(field, "t:") && !crypto.IsSealed(value) {
				t.Fatalf("映射值未加密（key=%s field=%s）", key, field)
			}
		}
	}
}

// TestRedisDedupeIsHMAC 去重索引不得是裸 sha256（低熵 PII 可被字典反推）。
func TestRedisDedupeIsHMAC(t *testing.T) {
	configure(t)
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := tokenvault.NewWithClient(client)

	ctx := context.Background()
	if _, err := store.Put(ctx, sessionScope("7", "sess-1"), "phone", "13800138000", time.Minute); err != nil {
		t.Fatalf("Put: %v", err)
	}
	keys := mr.Keys()
	if len(keys) != 1 {
		t.Fatalf("scope key 数 = %d, want 1", len(keys))
	}
	fields, err := client.HKeys(ctx, keys[0]).Result()
	if err != nil {
		t.Fatalf("HKeys: %v", err)
	}
	var dedupe []string
	for _, f := range fields {
		if strings.HasPrefix(f, "d:") {
			dedupe = append(dedupe, f)
		}
	}
	if len(dedupe) != 1 {
		t.Fatalf("去重 field 数 = %d, want 1", len(dedupe))
	}
	// 裸 sha256 的 hex 不应出现（用真实计算值断言，避免写死错误前缀）。
	bareSum := sha256.Sum256([]byte("phone\x0013800138000"))
	bare := "d:" + hex.EncodeToString(bareSum[:])
	if dedupe[0] == bare {
		t.Fatalf("去重索引是裸 sha256: %s", dedupe[0])
	}
	if len(dedupe[0]) != len("d:")+64 {
		t.Fatalf("去重索引长度不对: %s", dedupe[0])
	}
}

func TestCloseDoesNotCloseExternalClient(t *testing.T) {
	configure(t)
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := tokenvault.NewWithClient(client)
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("Close 不应关闭外部 client: %v", err)
	}
}

// TestMemoryScopeCap 内存实现有硬上限：满后新 scope 返回 ErrScopeFull。
func TestMemoryScopeCap(t *testing.T) {
	configure(t)
	store := tokenvault.NewWithClient(nil)
	ctx := context.Background()
	for i := 0; i < 4096; i++ {
		scope := tokenvault.Scope{Kind: tokenvault.ScopeSession, OwnerID: "7", ID: "sess-" + strings.Repeat("x", i%4) + itoa(i)}
		if _, err := store.Put(ctx, scope, "email", "a@b.com", time.Hour); err != nil {
			t.Fatalf("Put #%d: %v", i, err)
		}
	}
	// 第 4097 个新 scope 必须被拒绝。
	if _, err := store.Put(ctx, sessionScope("7", "overflow-scope"), "email", "a@b.com", time.Hour); !errors.Is(err, tokenvault.ErrScopeFull) {
		t.Fatalf("超上限应返回 ErrScopeFull, got %v", err)
	}
	// 已有 scope 仍可写入与读取。
	if _, err := store.Put(ctx, tokenvault.Scope{Kind: tokenvault.ScopeSession, OwnerID: "7", ID: "sess-0"}, "email", "b@b.com", time.Hour); err != nil {
		t.Fatalf("已有 scope 写入失败: %v", err)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

// TestRedisSnapshotDoesNotRenewTTL Snapshot(ttl=0) 不续期，避免默认 TTL 覆盖配置值。
func TestRedisSnapshotDoesNotRenewTTL(t *testing.T) {
	configure(t)
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := tokenvault.NewWithClient(client)

	ctx := context.Background()
	scope := sessionScope("7", "sess-ttl")
	if _, err := store.Put(ctx, scope, "email", "a@b.com", time.Hour); err != nil {
		t.Fatalf("Put: %v", err)
	}
	keys := mr.Keys()
	if len(keys) != 1 {
		t.Fatalf("key 数 = %d, want 1", len(keys))
	}
	before := mr.TTL(keys[0])
	mr.FastForward(5 * time.Minute)
	if _, err := store.Snapshot(ctx, scope, 0); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	after := mr.TTL(keys[0])
	if after > before {
		t.Fatalf("Snapshot(ttl=0) 不应续期: before=%v after=%v", before, after)
	}
	// 仍应可读。
	if _, err := store.Snapshot(ctx, scope, 0); err != nil {
		t.Fatalf("Snapshot after fast-forward: %v", err)
	}
}
