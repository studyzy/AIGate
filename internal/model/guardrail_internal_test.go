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

package model

// 白盒单测：删除密钥 / 用户时同一事务内清空对应的 guardrail_bindings；
// 删除上游模型**不得**触碰 scope=model 绑定（该作用域的 target 是下游 service_models.id）。
//
// 必须断内部实现而非黑盒断言的理由：目标不存在时 DeleteProviderModel / DeleteAPIKey 是幂等
// no-op，黑盒无法区分「级联删除生效」与「本来就没有绑定」；另外 DeleteUser 用裸 SQL
// 批量删密钥、不经过 DeleteAPIKey，是设计点名容易漏掉的缺口，只能在这里钉住。

import (
	"context"
	"path/filepath"
	"testing"
)

// newInternalTestStore 为同包测试创建隔离的 SQLite Store（已建表，测试结束自动关闭）。
func newInternalTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(DBTypeSQLite, filepath.Join(t.TempDir(), "guardrail.db"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// internalTestGuardrail 入库一条护栏并返回其 ID。
func internalTestGuardrail(t *testing.T, store *Store, name string) uint {
	t.Helper()
	g := &Guardrail{Name: name, Kind: "keyword", Enabled: true, Action: "block",
		FailureMode: "fail_closed", StreamMode: "observe", TimeoutMS: 3000, Config: "{}"}
	if err := store.CreateGuardrail(context.Background(), g); err != nil {
		t.Fatalf("create guardrail %q: %v", name, err)
	}
	return g.ID
}

// internalTestModel 入库一个模型并返回其 ID。
func internalTestModel(t *testing.T, store *Store, modelID string) uint {
	t.Helper()
	m := &ProviderModel{Provider: "test-provider", ModelID: modelID, ModelName: modelID, URL: "https://upstream.test/v1",
		ModelType: ModelTypeOpenAI, QuotaDay: -1, Enabled: true}
	if err := store.CreateProviderModel(context.Background(), m); err != nil {
		t.Fatalf("create provider model %q: %v", modelID, err)
	}
	return m.ID
}

// internalTestServiceModel 入库一个下游模型并返回其 ID（scope=model 绑定的 target_id 口径）。
func internalTestServiceModel(t *testing.T, store *Store, name string) uint {
	t.Helper()
	svc := &ServiceModel{Name: name, Enabled: true}
	if err := store.CreateServiceModel(context.Background(), svc); err != nil {
		t.Fatalf("create service model %q: %v", name, err)
	}
	return svc.ID
}

// internalTestKey 入库一个属于 ownerID 的密钥并返回其 ID。
func internalTestKey(t *testing.T, store *Store, ownerID uint, name string) uint {
	t.Helper()
	_, hash, prefix, err := GenerateToken(TokenPrefixKey)
	if err != nil {
		t.Fatalf("generate key token: %v", err)
	}
	k := &APIKey{Name: name, UserID: ownerID, ProxyTokenHash: hash, ProxyTokenPrefix: prefix}
	if err := store.CreateAPIKeyWithServiceModels(context.Background(), k, nil); err != nil {
		t.Fatalf("create api key %q: %v", name, err)
	}
	return k.ID
}

// internalTestUser 入库一个用户并返回其 ID。
func internalTestUser(t *testing.T, store *Store, name string) uint {
	t.Helper()
	_, hash, prefix, err := GenerateToken(TokenPrefixAccess)
	if err != nil {
		t.Fatalf("generate user token: %v", err)
	}
	u := &User{Username: name, APITokenHash: hash, APITokenPrefix: prefix}
	if err := store.CreateUser(context.Background(), u); err != nil {
		t.Fatalf("create user %q: %v", name, err)
	}
	return u.ID
}

// countGuardrailBindings 统计满足条件的绑定行数（直接读表，绕过 Store 的筛选口径）。
func countGuardrailBindings(t *testing.T, store *Store, where string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := store.db.Model(&GuardrailBinding{}).Where(where, args...).Count(&n).Error; err != nil {
		t.Fatalf("count guardrail bindings (%s): %v", where, err)
	}
	return n
}

// TestDeleteProviderModelKeepsGuardrailBindings 钉住维度改向后的删除语义（裁决 37）：
// scope=model 的 target_id 是下游 service_models.id，删上游模型不得触碰这些绑定。
//
// 反证的是真实事故：两表 ID 各自自增，若沿用「按 id 删 scope=model」的旧清理，
// 删掉上游模型 1 会顺手删掉 ID 恰为 1 的下游绑定，是一次静默的数据损坏。
func TestDeleteProviderModelKeepsGuardrailBindings(t *testing.T) {
	store := newInternalTestStore(t)
	ctx := context.Background()
	guardrailID := internalTestGuardrail(t, store, "model-scope")
	deletedModelID := internalTestModel(t, store, "to-delete")
	// 下游 ID 与待删上游 ID 相同，确保用例真的覆盖「ID 撞车」这一路径。
	svc := &ServiceModel{ID: deletedModelID, Name: "downstream-collision", Enabled: true}
	if err := store.CreateServiceModel(ctx, svc); err != nil {
		t.Fatalf("create colliding service model: %v", err)
	}

	if err := store.ReplaceGuardrailBindings(ctx, guardrailID, []GuardrailBinding{
		{Scope: GuardrailScopeSite, Enabled: true},
		{Scope: GuardrailScopeModel, TargetID: deletedModelID, Enabled: true},
	}); err != nil {
		t.Fatalf("replace bindings: %v", err)
	}

	if err := store.DeleteProviderModel(ctx, deletedModelID); err != nil {
		t.Fatalf("delete provider model: %v", err)
	}

	if n := countGuardrailBindings(t, store, "scope = ? AND target_id = ?", GuardrailScopeModel, deletedModelID); n != 1 {
		t.Errorf("删除上游模型后 scope=model 绑定数 = %d, want 1（下游维度的绑定不得被上游删除误删）", n)
	}
	if n := countGuardrailBindings(t, store, "scope = ?", GuardrailScopeSite); n != 1 {
		t.Errorf("站点级绑定数 = %d, want 1", n)
	}
}

// TestDeleteAPIKeyCleansGuardrailBindings 覆盖删除密钥时清掉 scope=key 的绑定。
func TestDeleteAPIKeyCleansGuardrailBindings(t *testing.T) {
	store := newInternalTestStore(t)
	ctx := context.Background()
	guardrailID := internalTestGuardrail(t, store, "key-scope")
	ownerID := internalTestUser(t, store, "key-owner")
	deletedKeyID := internalTestKey(t, store, ownerID, "to-delete")
	keptKeyID := internalTestKey(t, store, ownerID, "to-keep")

	if err := store.ReplaceGuardrailBindings(ctx, guardrailID, []GuardrailBinding{
		{Scope: GuardrailScopeKey, TargetID: deletedKeyID, Enabled: true},
		{Scope: GuardrailScopeKey, TargetID: keptKeyID, Enabled: true},
	}); err != nil {
		t.Fatalf("replace bindings: %v", err)
	}

	if err := store.DeleteAPIKey(ctx, deletedKeyID); err != nil {
		t.Fatalf("delete api key: %v", err)
	}

	if n := countGuardrailBindings(t, store, "scope = ? AND target_id = ?", GuardrailScopeKey, deletedKeyID); n != 0 {
		t.Errorf("删除密钥后仍残留 %d 条 scope=key 绑定", n)
	}
	if n := countGuardrailBindings(t, store, "scope = ? AND target_id = ?", GuardrailScopeKey, keptKeyID); n != 1 {
		t.Errorf("其他密钥的绑定数 = %d, want 1", n)
	}
}

// TestDeleteUserCleansGuardrailBindings 覆盖设计点名的缺口：
// DeleteUser 用裸 SQL 批量删密钥、不经过 DeleteAPIKey，必须在本方法里清掉
// 该用户名下全部密钥的 scope=key 绑定；其他用户的 key 绑定不受影响。
func TestDeleteUserCleansGuardrailBindings(t *testing.T) {
	store := newInternalTestStore(t)
	ctx := context.Background()
	guardrailID := internalTestGuardrail(t, store, "user-scope")

	deletedUserID := internalTestUser(t, store, "to-delete")
	firstKeyID := internalTestKey(t, store, deletedUserID, "first-key")
	secondKeyID := internalTestKey(t, store, deletedUserID, "second-key")
	otherUserID := internalTestUser(t, store, "other")
	otherKeyID := internalTestKey(t, store, otherUserID, "other-key")

	if err := store.ReplaceGuardrailBindings(ctx, guardrailID, []GuardrailBinding{
		{Scope: GuardrailScopeKey, TargetID: firstKeyID, Enabled: true},
		{Scope: GuardrailScopeKey, TargetID: secondKeyID, Enabled: true},
		{Scope: GuardrailScopeKey, TargetID: otherKeyID, Enabled: true},
	}); err != nil {
		t.Fatalf("replace bindings: %v", err)
	}

	if err := store.DeleteUser(ctx, deletedUserID); err != nil {
		t.Fatalf("delete user: %v", err)
	}

	for _, keyID := range []uint{firstKeyID, secondKeyID} {
		if n := countGuardrailBindings(t, store, "scope = ? AND target_id = ?", GuardrailScopeKey, keyID); n != 0 {
			t.Errorf("删除用户后密钥 %d 仍残留 %d 条 scope=key 绑定", keyID, n)
		}
	}
	if n := countGuardrailBindings(t, store, "scope = ? AND target_id = ?", GuardrailScopeKey, otherKeyID); n != 1 {
		t.Errorf("其他用户密钥的绑定数 = %d, want 1", n)
	}

	// 该用户的密钥行本身也必须被删掉（原有行为不被本次改动破坏）。
	var keys int64
	if err := store.db.Model(&APIKey{}).Where("user_id = ?", deletedUserID).Count(&keys).Error; err != nil {
		t.Fatalf("count user keys: %v", err)
	}
	if keys != 0 {
		t.Errorf("删除用户后仍残留 %d 条密钥", keys)
	}
}

// TestDeleteUserWithoutKeysKeepsSiteBindings 覆盖无密钥用户的删除路径：
// 不能因为 keyIDs 为空而误删站点级（或模型级）绑定。
func TestDeleteUserWithoutKeysKeepsSiteBindings(t *testing.T) {
	store := newInternalTestStore(t)
	ctx := context.Background()
	guardrailID := internalTestGuardrail(t, store, "site-scope")
	modelID := internalTestServiceModel(t, store, "guardrail-target")
	userID := internalTestUser(t, store, "keyless")

	if err := store.ReplaceGuardrailBindings(ctx, guardrailID, []GuardrailBinding{
		{Scope: GuardrailScopeSite, Enabled: true},
		{Scope: GuardrailScopeModel, TargetID: modelID, Enabled: true},
	}); err != nil {
		t.Fatalf("replace bindings: %v", err)
	}

	if err := store.DeleteUser(ctx, userID); err != nil {
		t.Fatalf("delete keyless user: %v", err)
	}

	if n := countGuardrailBindings(t, store, "scope = ?", GuardrailScopeSite); n != 1 {
		t.Errorf("站点级绑定数 = %d, want 1（不得误删）", n)
	}
	if n := countGuardrailBindings(t, store, "scope = ? AND target_id = ?", GuardrailScopeModel, modelID); n != 1 {
		t.Errorf("模型级绑定数 = %d, want 1（不得误删）", n)
	}
}
