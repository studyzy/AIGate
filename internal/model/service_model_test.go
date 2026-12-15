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
	upstream := mustCreateAIModel(t, store, "upstream")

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

	upstream := mustCreateAIModel(t, store, "off-upstream")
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
	upstream := mustCreateAIModel(t, store, "scoped-upstream")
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
