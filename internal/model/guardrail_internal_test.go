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
// 删除上游模型**不得**触碰 scope=model 绑定（该作用域的 target 是 ai_model 的 down 行）。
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
	m := &AIModel{Provider: "test-provider", ModelID: modelID, ModelName: modelID, URL: "https://upstream.test/v1",
		ProtocolType: ModelTypeOpenAI, QuotaDay: -1, Enabled: true}
	if err := store.CreateProviderModel(context.Background(), m); err != nil {
		t.Fatalf("create provider model %q: %v", modelID, err)
	}
	return m.ID
}

// internalTestServiceModel 入库一个下游模型并返回其 ID（scope=model 绑定的 target_id 口径）。
func internalTestServiceModel(t *testing.T, store *Store, name string) uint {
	t.Helper()
	svc := &AIModel{Name: name, Enabled: true}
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

// TestDeleteProviderModelKeepsDownstreamGuardrailBindings 钉住合并单表后的删除语义（裁决 37）：
// scope=model 的 target_id 是 ai_model 的 down 行，删上游模型（只删 up 行）不得触碰这些绑定。
//
// 合并后 up 行与 down 行共用同一个自增 ID 空间，不再有「两表 ID 各自自增、可以撞车」的前提；
// 这里反证的是真实的不变量：模型 ID 1（up 行）被删后，另一个 down 行的 scope=model 绑定仍然
// 完整存在，删除路径也不会因为删除 up 行而误删模型级/站点级绑定。
func TestDeleteProviderModelKeepsDownstreamGuardrailBindings(t *testing.T) {
	store := newInternalTestStore(t)
	ctx := context.Background()
	guardrailID := internalTestGuardrail(t, store, "model-scope")
	deletedModelID := internalTestModel(t, store, "to-delete")
	// 下游行 ID 与待删上游行 ID 不同（单表自增），绑定点指向这个下游行。
	svc := &AIModel{Name: "downstream-kept", Enabled: true}
	if err := store.CreateServiceModel(ctx, svc); err != nil {
		t.Fatalf("create downstream service model: %v", err)
	}
	if svc.ID == deletedModelID {
		t.Fatalf("test premise broken: downstream ID %d equals deleted upstream ID", svc.ID)
	}

	if err := store.ReplaceGuardrailBindings(ctx, guardrailID, []GuardrailBinding{
		{Scope: GuardrailScopeSite, Enabled: true},
		{Scope: GuardrailScopeModel, TargetID: svc.ID, Enabled: true},
	}); err != nil {
		t.Fatalf("replace bindings: %v", err)
	}

	if err := store.DeleteProviderModel(ctx, deletedModelID); err != nil {
		t.Fatalf("delete provider model: %v", err)
	}

	if n := countGuardrailBindings(t, store, "scope = ? AND target_id = ?", GuardrailScopeModel, svc.ID); n != 1 {
		t.Errorf("删除上游模型后 scope=model 绑定数 = %d, want 1（下游维度的绑定不得被上游删除误删）", n)
	}
	if n := countGuardrailBindings(t, store, "scope = ?", GuardrailScopeSite); n != 1 {
		t.Errorf("站点级绑定数 = %d, want 1", n)
	}
	// 删除的只能是 up 行：下游行与它的绑定都必须留在表里。
	var remaining int64
	if err := store.db.Model(&AIModel{}).Where("id = ?", deletedModelID).Count(&remaining).Error; err != nil {
		t.Fatalf("count deleted upstream row: %v", err)
	}
	if remaining != 0 {
		t.Errorf("上游行 %d 仍残留 %d 条", deletedModelID, remaining)
	}
	// 反向不变量：DeleteProviderModel 不能删 down 行（有自己的一套级联）。
	if err := store.DeleteProviderModel(ctx, svc.ID); err == nil {
		t.Errorf("DeleteProviderModel(down row) succeeded, want error")
	}
	if n := countGuardrailBindings(t, store, "scope = ? AND target_id = ?", GuardrailScopeModel, svc.ID); n != 1 {
		t.Errorf("尝试删下游行后 scope=model 绑定数 = %d, want 1", n)
	}
}

// TestGuardrailModelBindingRequiresDownRow 钉住单表语义：scope=model 的 target_id 必须
// 指向 ai_model 的 down 行；指向 up 行（合法存在但不是下游模型）必须被拒绝为参数错误。
//
// 合并前粒度校验不存在（两张表各自成立即可），合并后 ensureServiceModelExists 必须按
// model_type='down' 过滤，否则把上游行绑成模型级护栏会静默生效。
func TestGuardrailModelBindingRequiresDownRow(t *testing.T) {
	store := newInternalTestStore(t)
	ctx := context.Background()
	guardrailID := internalTestGuardrail(t, store, "model-scope-requires-down")
	upID := internalTestModel(t, store, "up-row-target")
	downID := internalTestServiceModel(t, store, "down-row-target")

	if err := store.ReplaceGuardrailBindings(ctx, guardrailID, []GuardrailBinding{
		{Scope: GuardrailScopeModel, TargetID: upID, Enabled: true},
	}); err == nil {
		t.Fatal("scope=model binding targeting an up row succeeded, want error")
	} else if !IsValidationError(err) {
		t.Fatalf("up-row binding err = %v, want validation error", err)
	}
	if n := countGuardrailBindings(t, store, "scope = ? AND target_id = ?", GuardrailScopeModel, upID); n != 0 {
		t.Errorf("up-row binding persisted: %d rows, want 0", n)
	}

	// down 行正常通过。
	if err := store.ReplaceGuardrailBindings(ctx, guardrailID, []GuardrailBinding{
		{Scope: GuardrailScopeModel, TargetID: downID, Enabled: true},
	}); err != nil {
		t.Fatalf("scope=model binding targeting a down row: %v", err)
	}
	if n := countGuardrailBindings(t, store, "scope = ? AND target_id = ?", GuardrailScopeModel, downID); n != 1 {
		t.Errorf("down-row binding count = %d, want 1", n)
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
