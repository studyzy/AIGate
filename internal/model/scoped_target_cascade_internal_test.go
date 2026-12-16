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
//

package model

// 白盒单测：删除密钥 / 用户 / 分组时，同一事务内清掉 scope=key / user / group 的
// 路由关联边（Spec §7 / 裁决 34）。
//
// 必须断内部实现而非黑盒断言的理由：这些实体的 ID 自增且回收复用，TargetsMatchScope
// 只比较数值 scope_id；悬空边会在新实体沿用旧 ID 时被最具体档命中并劫持路由。
// 另外 DeleteUser 用裸 SQL 批量删密钥、不经过 DeleteAPIKey，只能在这里钉住。

import (
	"context"
	"testing"
)

// countRouteTargets 统计满足条件的关联边行数（直接读表，绕过 Store 的筛选口径）。
func countRouteTargets(t *testing.T, store *Store, where string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := store.db.Model(&ServiceModelTarget{}).Where(where, args...).Count(&n).Error; err != nil {
		t.Fatalf("count service model targets (%s): %v", where, err)
	}
	return n
}

// internalTestGroup 入库一个分组并返回其 ID。
func internalTestGroup(t *testing.T, store *Store, name string) uint {
	t.Helper()
	g := &Group{Name: name}
	if err := store.CreateGroup(context.Background(), g); err != nil {
		t.Fatalf("create group %q: %v", name, err)
	}
	return g.ID
}

// internalTestRouteTarget 入库一条关联边并返回其 ID。
func internalTestRouteTarget(
	t *testing.T,
	store *Store,
	svcID, upstreamID uint,
	scope string,
	scopeID uint,
) uint {
	t.Helper()
	edge := &ServiceModelTarget{
		ServiceModelID: svcID, ProviderModelID: upstreamID,
		Scope: scope, ScopeID: scopeID, Enabled: true,
	}
	if err := store.CreateServiceModelTarget(context.Background(), edge); err != nil {
		t.Fatalf("create route target (%s %d): %v", scope, scopeID, err)
	}
	return edge.ID
}

// TestDeleteAPIKeyCleansKeyScopedTargets 覆盖删除密钥时清掉 scope=key 的关联边。
func TestDeleteAPIKeyCleansKeyScopedTargets(t *testing.T) {
	store := newInternalTestStore(t)
	ctx := context.Background()
	svcID := internalTestServiceModel(t, store, "key-scope-cascade")
	upstreamID := internalTestModel(t, store, "key-scope-up")
	ownerID := internalTestUser(t, store, "cascade-key-owner")
	deletedKeyID := internalTestKey(t, store, ownerID, "cascade-key")
	keptKeyID := internalTestKey(t, store, ownerID, "cascade-kept-key")

	deletedEdge := internalTestRouteTarget(t, store, svcID, upstreamID, RouterScopeKey, deletedKeyID)
	keptEdge := internalTestRouteTarget(t, store, svcID, upstreamID, RouterScopeKey, keptKeyID)

	if err := store.DeleteAPIKey(ctx, deletedKeyID); err != nil {
		t.Fatalf("delete api key: %v", err)
	}

	if n := countRouteTargets(t, store, "id = ?", deletedEdge); n != 0 {
		t.Errorf("删除密钥后仍残留 %d 条 scope=key 关联边", n)
	}
	if n := countRouteTargets(t, store, "id = ?", keptEdge); n != 1 {
		t.Errorf("其他密钥的关联边数 = %d, want 1", n)
	}
}

// TestDeleteUserCleansUserAndKeyScopedTargets 覆盖删除用户时清掉 scope=user 与名下密钥
// scope=key 的关联边；其他用户及其密钥的边不受影响。
func TestDeleteUserCleansUserAndKeyScopedTargets(t *testing.T) {
	store := newInternalTestStore(t)
	ctx := context.Background()
	svcID := internalTestServiceModel(t, store, "user-scope-cascade")
	upstreamID := internalTestModel(t, store, "user-scope-up")

	userID := internalTestUser(t, store, "cascade-owner")
	keyID := internalTestKey(t, store, userID, "cascade-key")
	otherUserID := internalTestUser(t, store, "cascade-other")
	otherKeyID := internalTestKey(t, store, otherUserID, "cascade-other-key")

	userEdge := internalTestRouteTarget(t, store, svcID, upstreamID, RouterScopeUser, userID)
	keyEdge := internalTestRouteTarget(t, store, svcID, upstreamID, RouterScopeKey, keyID)
	otherUserEdge := internalTestRouteTarget(t, store, svcID, upstreamID, RouterScopeUser, otherUserID)
	otherKeyEdge := internalTestRouteTarget(t, store, svcID, upstreamID, RouterScopeKey, otherKeyID)

	if err := store.DeleteUser(ctx, userID); err != nil {
		t.Fatalf("delete user: %v", err)
	}

	for _, edgeID := range []uint{userEdge, keyEdge} {
		if n := countRouteTargets(t, store, "id = ?", edgeID); n != 0 {
			t.Errorf("删除用户后仍残留 %d 条关联边 %d", n, edgeID)
		}
	}
	for _, edgeID := range []uint{otherUserEdge, otherKeyEdge} {
		if n := countRouteTargets(t, store, "id = ?", edgeID); n != 1 {
			t.Errorf("其他实体的关联边 %d 数 = %d, want 1", edgeID, n)
		}
	}
}

// TestDeleteGroupCleansGroupScopedTargets 覆盖删除分组时清掉 scope=group 的关联边；
// 其他分组与 global 边不受影响。
func TestDeleteGroupCleansGroupScopedTargets(t *testing.T) {
	store := newInternalTestStore(t)
	ctx := context.Background()
	svcID := internalTestServiceModel(t, store, "group-scope-cascade")
	upstreamID := internalTestModel(t, store, "group-scope-up")

	groupID := internalTestGroup(t, store, "cascade-group")
	otherGroupID := internalTestGroup(t, store, "cascade-other-group")

	groupEdge := internalTestRouteTarget(t, store, svcID, upstreamID, RouterScopeGroup, groupID)
	otherEdge := internalTestRouteTarget(t, store, svcID, upstreamID, RouterScopeGroup, otherGroupID)
	globalEdge := internalTestRouteTarget(t, store, svcID, upstreamID, RouterScopeGlobal, 0)

	if err := store.DeleteGroup(ctx, groupID); err != nil {
		t.Fatalf("delete group: %v", err)
	}

	if n := countRouteTargets(t, store, "id = ?", groupEdge); n != 0 {
		t.Errorf("删除分组后仍残留 %d 条 scope=group 关联边", n)
	}
	if n := countRouteTargets(t, store, "id = ?", otherEdge); n != 1 {
		t.Errorf("其他分组的关联边数 = %d, want 1", n)
	}
	if n := countRouteTargets(t, store, "id = ?", globalEdge); n != 1 {
		t.Errorf("global 关联边数 = %d, want 1", n)
	}
}
