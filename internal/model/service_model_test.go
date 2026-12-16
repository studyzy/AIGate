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

package model_test

import (
	"errors"
	"testing"

	"aigate/internal/model"
)

// TestNormalizeServiceModelName 固定 name_key 的归一化口径：小写、trim、'/' 与 ':' 等价 '-'。
func TestNormalizeServiceModelName(t *testing.T) {
	cases := map[string]string{
		"A/B":      "a-b",
		" gpt:4o ": "gpt-4o",
	}
	for in, want := range cases {
		if got := model.NormalizeServiceModelName(in); got != want {
			t.Errorf("NormalizeServiceModelName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestCreateServiceModelNameKeyUnique 归一化后同名（含大小写差异）必须被拒绝，避免请求匹配歧义。
func TestCreateServiceModelNameKeyUnique(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	first := &model.ServiceModel{Name: "a/b", Enabled: true}
	if err := store.CreateServiceModel(ctx, first); err != nil {
		t.Fatalf("create service model %q: %v", first.Name, err)
	}
	if first.NameKey != "a-b" {
		t.Fatalf("name_key = %q, want %q", first.NameKey, "a-b")
	}
	for _, name := range []string{"a-b", "A-B"} {
		err := store.CreateServiceModel(ctx, &model.ServiceModel{Name: name, Enabled: true})
		if !errors.Is(err, model.ErrNameKeyTaken) {
			t.Errorf("create %q: err = %v, want ErrNameKeyTaken", name, err)
		}
	}
	got, err := store.GetServiceModelByNameKey(ctx, "a-b")
	if err != nil {
		t.Fatalf("get by name_key: %v", err)
	}
	if got.ID != first.ID {
		t.Errorf("get by name_key returned id %d, want %d", got.ID, first.ID)
	}
}

// TestUpdateServiceModelRecomputesNameKey 改名后 name_key 同步重算，且撞名更新被拒绝。
func TestUpdateServiceModelRecomputesNameKey(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	first := &model.ServiceModel{Name: "a/b", Enabled: true}
	if err := store.CreateServiceModel(ctx, first); err != nil {
		t.Fatalf("create first service model: %v", err)
	}
	second := &model.ServiceModel{Name: "other", Enabled: true}
	if err := store.CreateServiceModel(ctx, second); err != nil {
		t.Fatalf("create second service model: %v", err)
	}

	updated, err := store.UpdateServiceModel(ctx, second.ID, map[string]any{"name": "New:Name"})
	if err != nil {
		t.Fatalf("update name: %v", err)
	}
	if updated.NameKey != "new-name" {
		t.Errorf("name_key = %q, want %q", updated.NameKey, "new-name")
	}
	got, err := store.GetServiceModelByNameKey(ctx, "new-name")
	if err != nil {
		t.Fatalf("get by recomputed name_key: %v", err)
	}
	if got.ID != second.ID {
		t.Errorf("get by recomputed name_key returned id %d, want %d", got.ID, second.ID)
	}

	if _, err := store.UpdateServiceModel(ctx, second.ID, map[string]any{"name": "A-B"}); !errors.Is(err, model.ErrNameKeyTaken) {
		t.Errorf("update to conflicting name: err = %v, want ErrNameKeyTaken", err)
	}
	unchanged, err := store.GetServiceModelByNameKey(ctx, "new-name")
	if err != nil {
		t.Fatalf("get after rejected update: %v", err)
	}
	if unchanged.Name != "New:Name" {
		t.Errorf("rejected update changed name to %q", unchanged.Name)
	}
}

// TestTargetUniqueConstraint 同一四元组重复建边必须命中唯一约束（供管理面映射 409）。
func TestTargetUniqueConstraint(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	svc := &model.ServiceModel{Name: "routed", Enabled: true}
	if err := store.CreateServiceModel(ctx, svc); err != nil {
		t.Fatalf("create service model: %v", err)
	}
	upstream := mustCreateProviderModel(t, store, "upstream")

	first := &model.ServiceModelTarget{
		ServiceModelID: svc.ID, ProviderModelID: upstream.ID,
		Scope: model.RouterScopeGlobal, Enabled: true,
	}
	if err := store.CreateServiceModelTarget(ctx, first); err != nil {
		t.Fatalf("create target: %v", err)
	}
	duplicate := &model.ServiceModelTarget{
		ServiceModelID: svc.ID, ProviderModelID: upstream.ID,
		Scope: model.RouterScopeGlobal, Enabled: true,
	}
	if err := store.CreateServiceModelTarget(ctx, duplicate); !model.IsDuplicated(err) {
		t.Errorf("duplicate target: err = %v, want unique key violation", err)
	}
}

// TestCreateDisabledServiceModelAndTarget 显式要求停用时不得被默认值翻转为启用。
func TestCreateDisabledServiceModelAndTarget(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	svc := &model.ServiceModel{Name: "off", Enabled: false}
	if err := store.CreateServiceModel(ctx, svc); err != nil {
		t.Fatalf("create disabled service model: %v", err)
	}
	gotSvc, err := store.GetServiceModel(ctx, svc.ID)
	if err != nil {
		t.Fatalf("get service model: %v", err)
	}
	if gotSvc.Enabled {
		t.Errorf("service model created with Enabled=false is enabled after create")
	}

	upstream := mustCreateProviderModel(t, store, "off-upstream")
	target := &model.ServiceModelTarget{
		ServiceModelID: svc.ID, ProviderModelID: upstream.ID,
		Scope: model.RouterScopeGlobal, Enabled: false,
	}
	if err := store.CreateServiceModelTarget(ctx, target); err != nil {
		t.Fatalf("create disabled target: %v", err)
	}
	gotTarget, err := store.GetServiceModelTarget(ctx, target.ID)
	if err != nil {
		t.Fatalf("get target: %v", err)
	}
	if gotTarget.Enabled {
		t.Errorf("target created with Enabled=false is enabled after create")
	}
}

// TestUpdateServiceModelFieldTypesAndNoMutation 非字符串 name 明确报错，且不改写调用方的 fields。
func TestUpdateServiceModelFieldTypesAndNoMutation(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	svc := &model.ServiceModel{Name: "original", Enabled: true}
	if err := store.CreateServiceModel(ctx, svc); err != nil {
		t.Fatalf("create service model: %v", err)
	}
	fields := map[string]any{"name": "Renamed"}
	updated, err := store.UpdateServiceModel(ctx, svc.ID, fields)
	if err != nil {
		t.Fatalf("update name: %v", err)
	}
	if updated.NameKey != "renamed" {
		t.Errorf("name_key = %q, want %q", updated.NameKey, "renamed")
	}
	if _, leaked := fields["name_key"]; leaked || len(fields) != 1 {
		t.Errorf("caller fields map was mutated: %v", fields)
	}

	bad := map[string]any{"name": float64(7)}
	if _, err := store.UpdateServiceModel(ctx, svc.ID, bad); !model.IsValidationError(err) {
		t.Errorf("non-string name: err = %v, want validation error", err)
	}
	unchanged, err := store.GetServiceModel(ctx, svc.ID)
	if err != nil {
		t.Fatalf("get after rejected update: %v", err)
	}
	if unchanged.Name != "Renamed" || unchanged.NameKey != "renamed" {
		t.Errorf("rejected update changed row: name = %q, name_key = %q", unchanged.Name, unchanged.NameKey)
	}
}

// TestUpdateServiceModelTargetFieldTypesAndNoMutation JSON 常见数值形态必须生效，
// 非法类型明确报错，且不改写调用方的 fields。
func TestUpdateServiceModelTargetFieldTypesAndNoMutation(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	svc := &model.ServiceModel{Name: "scoped", Enabled: true}
	if err := store.CreateServiceModel(ctx, svc); err != nil {
		t.Fatalf("create service model: %v", err)
	}
	upstream := mustCreateProviderModel(t, store, "scoped-upstream")
	target := &model.ServiceModelTarget{
		ServiceModelID: svc.ID, ProviderModelID: upstream.ID,
		Scope: model.RouterScopeGlobal, Enabled: true,
	}
	if err := store.CreateServiceModelTarget(ctx, target); err != nil {
		t.Fatalf("create target: %v", err)
	}

	fields := map[string]any{"scope": model.RouterScopeUser, "scope_id": float64(42)}
	updated, err := store.UpdateServiceModelTarget(ctx, target.ID, fields)
	if err != nil {
		t.Fatalf("update target with JSON number: %v", err)
	}
	if updated.Scope != model.RouterScopeUser || updated.ScopeID != 42 {
		t.Errorf("scope = %q, scope_id = %d, want user/42", updated.Scope, updated.ScopeID)
	}
	if v, ok := fields["scope_id"].(float64); !ok || v != 42 {
		t.Errorf("caller fields map was mutated: %v", fields)
	}

	strFields := map[string]any{"scope_id": "9"}
	updated, err = store.UpdateServiceModelTarget(ctx, target.ID, strFields)
	if err != nil {
		t.Fatalf("update target with numeric string: %v", err)
	}
	if updated.ScopeID != 9 {
		t.Errorf("scope_id = %d, want 9", updated.ScopeID)
	}

	for _, bad := range []map[string]any{
		{"scope_id": "not-a-number"},
		{"scope_id": -1},
		{"scope": float64(1)},
		{"scope_id": true},
	} {
		if _, err := store.UpdateServiceModelTarget(ctx, target.ID, bad); !model.IsValidationError(err) {
			t.Errorf("invalid fields %v: err = %v, want validation error", bad, err)
		}
	}
	unchanged, err := store.GetServiceModelTarget(ctx, target.ID)
	if err != nil {
		t.Fatalf("get after rejected updates: %v", err)
	}
	if unchanged.Scope != model.RouterScopeUser || unchanged.ScopeID != 9 {
		t.Errorf("rejected updates changed row: scope = %q, scope_id = %d", unchanged.Scope, unchanged.ScopeID)
	}
}

// TestDeleteServiceModelCascades 覆盖下游模型删除的级联契约（模型层）：
// 同一事务内清 service_model_targets、api_key_service_models 与 guardrail_bindings(scope=model)，
// 保留 scope=site/key 的护栏绑定与上游模型本身。
//
// 这里直接断言**绑定表**而非管理面视图：管理面的密钥绑定视图 inner-JOIN service_models，
// 下游名删掉后 JOIN 必然为空，用它断言等于没有断言。
func TestDeleteServiceModelCascades(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	owner := mustCreateUser(t, store, "cascade-owner")
	up := mustCreateProviderModel(t, store, "cascade-up")

	svc := &model.ServiceModel{Name: "Cascade-Downstream", Enabled: true, RoutingStrategy: "decision"}
	if err := store.CreateServiceModel(ctx, svc); err != nil {
		t.Fatalf("create service model: %v", err)
	}
	if err := store.CreateServiceModelTarget(ctx, &model.ServiceModelTarget{
		ServiceModelID: svc.ID, ProviderModelID: up.ID, Enabled: true,
	}); err != nil {
		t.Fatalf("create target: %v", err)
	}

	key, _ := newAPIKey(t, owner.ID)
	if err := store.CreateAPIKeyWithServiceModels(ctx, key, []uint{svc.ID}); err != nil {
		t.Fatalf("create key with service models: %v", err)
	}

	guardrail := mustCreateGuardrail(t, store, "cascade-guard")
	if err := store.ReplaceGuardrailBindings(ctx, guardrail.ID, []model.GuardrailBinding{
		{GuardrailID: guardrail.ID, Scope: model.GuardrailScopeSite, TargetID: 0, Enabled: true},
		{GuardrailID: guardrail.ID, Scope: model.GuardrailScopeModel, TargetID: svc.ID, Enabled: true},
		{GuardrailID: guardrail.ID, Scope: model.GuardrailScopeKey, TargetID: key.ID, Enabled: true},
	}); err != nil {
		t.Fatalf("replace guardrail bindings: %v", err)
	}

	if err := store.DeleteServiceModel(ctx, svc.ID); err != nil {
		t.Fatalf("delete service model: %v", err)
	}

	// 关联边清空。
	if rows, err := store.ListServiceModelTargets(ctx, svc.ID); err != nil || len(rows) != 0 {
		t.Errorf("targets after delete = %d, err %v, want 0", len(rows), err)
	}
	// 密钥绑定清空：直接查绑定表（只 JOIN api_keys 的聚合视图）。
	boundIDs, err := store.ListServiceModelIDsByOwner(ctx, owner.ID)
	if err != nil {
		t.Fatalf("list service model ids by owner: %v", err)
	}
	if len(boundIDs) != 0 {
		t.Errorf("api_key_service_models still references deleted service model: %v", boundIDs)
	}
	// 护栏绑定：scope=model 的行被清，site/key 保留。
	bindings, err := store.ListGuardrailBindings(ctx, guardrail.ID)
	if err != nil {
		t.Fatalf("list guardrail bindings: %v", err)
	}
	var scopes []string
	for _, b := range bindings {
		scopes = append(scopes, b.Scope)
	}
	if len(bindings) != 2 {
		t.Fatalf("guardrail bindings after delete = %v, want only site and key", scopes)
	}
	for _, b := range bindings {
		if b.Scope == model.GuardrailScopeModel {
			t.Errorf("scope=model binding survived the cascade: %+v", b)
		}
	}
	// 上游模型本身不受影响（它是独立实体，可能服务其它下游名）。
	if _, err := store.GetProviderModel(ctx, up.ID); err != nil {
		t.Errorf("provider model must survive downstream delete: %v", err)
	}
	// 下游模型行已删。
	if _, err := store.GetServiceModel(ctx, svc.ID); !model.IsNotFound(err) {
		t.Errorf("service model still present after delete: %v", err)
	}
}

// TestDeleteServiceModelUnknownID 覆盖删除不存在的下游模型：返回 ErrServiceModelNotFound。
func TestDeleteServiceModelUnknownID(t *testing.T) {
	store := newTestStore(t)
	err := store.DeleteServiceModel(testCtx(), 999999)
	if !errors.Is(err, model.ErrServiceModelNotFound) {
		t.Fatalf("delete unknown = %v, want ErrServiceModelNotFound", err)
	}
}
