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
	"strings"
	"testing"

	"aigate/internal/model"
)

// 创建密钥并绑定下游模型：token 可查、绑定视图按下游模型 ID 升序。
func TestCreateAPIKey_WithBindings(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	owner := mustCreateUser(t, store, "owner")
	first := mustCreateServiceModel(t, store, "First-Downstream")
	second := mustCreateServiceModel(t, store, "Second-Downstream")

	key, plain := mustCreateAPIKey(t, store, owner.ID, second.ID, first.ID)

	if key.ID == 0 {
		t.Fatal("key ID should be assigned")
	}
	if key.UserID != owner.ID {
		t.Fatalf("UserID = %d, want %d", key.UserID, owner.ID)
	}
	if !key.Enabled {
		t.Fatal("key should be enabled by default")
	}

	got, err := store.GetAPIKeyByTokenHash(ctx, model.HashToken(plain))
	if err != nil {
		t.Fatalf("GetAPIKeyByTokenHash: %v", err)
	}
	if got.ID != key.ID {
		t.Fatalf("GetAPIKeyByTokenHash id = %d, want %d", got.ID, key.ID)
	}
	if got.ProxyTokenPrefix != key.ProxyTokenPrefix {
		t.Fatalf("ProxyTokenPrefix = %q, want %q", got.ProxyTokenPrefix, key.ProxyTokenPrefix)
	}

	infos, err := store.ListKeyServiceModelBindings(ctx, key.ID, false)
	if err != nil {
		t.Fatalf("ListKeyServiceModelBindings: %v", err)
	}
	if len(infos) != 2 {
		t.Fatalf("ListKeyServiceModelBindings len = %d, want 2", len(infos))
	}
	// 视图按下游模型 ID 升序，与绑定写入顺序无关。
	if infos[0].ServiceModelID != first.ID || infos[1].ServiceModelID != second.ID {
		t.Fatalf("bindings = %+v, want [%d %d]", infos, first.ID, second.ID)
	}
	if infos[0].Name != "First-Downstream" || infos[0].NameKey != "first-downstream" {
		t.Fatalf("infos[0] = %+v, want the downstream name fields of %+v", infos[0], first)
	}

	if _, err := store.GetAPIKeyByTokenHash(ctx, model.HashToken("sk-unknown")); !model.IsNotFound(err) {
		t.Fatalf("GetAPIKeyByTokenHash(unknown) err = %v, want not found", err)
	}
}

// 绑定校验：重复 ID、引用不存在的下游模型均被拒绝，且拒绝时密钥不落库。
func TestCreateAPIKey_RejectsInvalidBindings(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	owner := mustCreateUser(t, store, "owner")
	svc := mustCreateServiceModel(t, store, "Valid-Downstream")

	tests := []struct {
		name     string
		bindings []uint
	}{
		{name: "duplicate-id", bindings: []uint{svc.ID, svc.ID}},
		{name: "missing-service-model", bindings: []uint{999999}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, plain := newAPIKey(t, owner.ID)
			if err := store.CreateAPIKeyWithServiceModels(ctx, key, tt.bindings); err == nil {
				t.Fatalf("CreateAPIKeyWithServiceModels(%s) succeeded, want error", tt.name)
			}
			if _, err := store.GetAPIKeyByTokenHash(ctx, model.HashToken(plain)); !model.IsNotFound(err) {
				t.Fatalf("rejected key should not be persisted: err = %v", err)
			}
		})
	}
}

// 更新密钥 + 换发 token：旧 token 立即失效，绑定不受影响。
func TestAPIKey_UpdateAndRotate(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	owner := mustCreateUser(t, store, "owner")
	svc := mustCreateServiceModel(t, store, "Rotate-Downstream")
	key, oldPlain := mustCreateAPIKey(t, store, owner.ID, svc.ID)
	oldHash := model.HashToken(oldPlain)

	updated, err := store.UpdateAPIKey(ctx, key.ID, map[string]any{
		"name":       "renamed-key",
		"max_tokens": 2048,
		"enabled":    false,
	})
	if err != nil {
		t.Fatalf("UpdateAPIKey: %v", err)
	}
	if updated.Name != "renamed-key" || updated.MaxTokens != 2048 || updated.Enabled {
		t.Fatalf("UpdateAPIKey = %+v, want name=renamed-key max_tokens=2048 enabled=false", updated)
	}
	if updated.ProxyTokenHash != oldHash {
		t.Fatal("UpdateAPIKey must not change token hash")
	}
	if _, err := store.GetAPIKeyByTokenHash(ctx, oldHash); err != nil {
		t.Fatalf("old token should still work before rotate: %v", err)
	}

	newPlain, display, err := store.RotateAPIKey(ctx, key.ID)
	if err != nil {
		t.Fatalf("RotateAPIKey: %v", err)
	}
	if newPlain == oldPlain {
		t.Fatal("rotated token equals old token")
	}
	if len(display) != 8+len("…")+4 {
		t.Fatalf("display = %q, want first-8 + … + last-4 format", display)
	}

	if _, err := store.GetAPIKeyByTokenHash(ctx, oldHash); !model.IsNotFound(err) {
		t.Fatalf("old token hash should be invalid after rotate: err = %v", err)
	}
	got, err := store.GetAPIKeyByTokenHash(ctx, model.HashToken(newPlain))
	if err != nil {
		t.Fatalf("new token hash lookup: %v", err)
	}
	if got.ID != key.ID {
		t.Fatalf("new token resolved id = %d, want %d", got.ID, key.ID)
	}
	if got.ProxyTokenPrefix != display {
		t.Fatalf("stored ProxyTokenPrefix = %q, want %q", got.ProxyTokenPrefix, display)
	}
	// 换发不影响绑定。
	infos, err := store.ListKeyServiceModelBindings(ctx, key.ID, false)
	if err != nil {
		t.Fatalf("ListKeyServiceModelBindings after rotate: %v", err)
	}
	if len(infos) != 1 || infos[0].ServiceModelID != svc.ID {
		t.Fatalf("bindings after rotate = %+v, want only %d", infos, svc.ID)
	}
}

// 删除密钥级联清理下游模型绑定。
func TestDeleteAPIKey_CascadesBindings(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	owner := mustCreateUser(t, store, "owner")
	first := mustCreateServiceModel(t, store, "Cascade-First")
	second := mustCreateServiceModel(t, store, "Cascade-Second")
	key, _ := mustCreateAPIKey(t, store, owner.ID, first.ID, second.ID)

	if err := store.DeleteAPIKey(ctx, key.ID); err != nil {
		t.Fatalf("DeleteAPIKey: %v", err)
	}
	if _, err := store.GetAPIKeyByID(ctx, key.ID); !model.IsNotFound(err) {
		t.Fatalf("deleted key still readable: err = %v", err)
	}
	infos, err := store.ListKeyServiceModelBindings(ctx, key.ID, false)
	if err != nil {
		t.Fatalf("ListKeyServiceModelBindings: %v", err)
	}
	if len(infos) != 0 {
		t.Fatalf("bindings after key delete = %+v, want none", infos)
	}
	// 下游模型本身不受影响。
	if _, err := store.GetServiceModel(ctx, first.ID); err != nil {
		t.Fatalf("service model should survive key delete: %v", err)
	}
}

// ReplaceKeyServiceModels 整体替换（旧绑定清空、新绑定生效），非法绑定被拒绝时保留原绑定。
func TestReplaceKeyServiceModels(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	owner := mustCreateUser(t, store, "owner")
	first := mustCreateServiceModel(t, store, "Replace-First")
	second := mustCreateServiceModel(t, store, "Replace-Second")
	third := mustCreateServiceModel(t, store, "Replace-Third")
	key, _ := mustCreateAPIKey(t, store, owner.ID, first.ID, second.ID)

	if err := store.ReplaceKeyServiceModels(ctx, key.ID, []uint{third.ID}); err != nil {
		t.Fatalf("ReplaceKeyServiceModels: %v", err)
	}

	infos, err := store.ListKeyServiceModelBindings(ctx, key.ID, false)
	if err != nil {
		t.Fatalf("ListKeyServiceModelBindings: %v", err)
	}
	if len(infos) != 1 || infos[0].ServiceModelID != third.ID {
		t.Fatalf("bindings after replace = %+v, want only service model %d", infos, third.ID)
	}

	// 非法绑定（引用不存在的下游模型）：原绑定保持不变（校验在删除前）。
	if err := store.ReplaceKeyServiceModels(ctx, key.ID, []uint{999999}); err == nil {
		t.Fatal("ReplaceKeyServiceModels with an unknown service model should be rejected")
	}
	infos, err = store.ListKeyServiceModelBindings(ctx, key.ID, false)
	if err != nil {
		t.Fatalf("ListKeyServiceModelBindings: %v", err)
	}
	if len(infos) != 1 || infos[0].ServiceModelID != third.ID {
		t.Fatalf("bindings changed by a rejected replace = %+v", infos)
	}
}

// ListKeyServiceModelBindings 的 onlyEnabled 开关：停用下游名的绑定在 onlyEnabled=true 时不出现。
func TestListKeyServiceModelBindings_OnlyEnabled(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	owner := mustCreateUser(t, store, "owner")
	enabled := mustCreateServiceModel(t, store, "Enabled-Downstream")
	disabled := mustCreateServiceModel(t, store, "Disabled-Downstream")
	if _, err := store.UpdateServiceModel(ctx, disabled.ID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable service model: %v", err)
	}

	key, _ := mustCreateAPIKey(t, store, owner.ID, enabled.ID, disabled.ID)

	all, err := store.ListKeyServiceModelBindings(ctx, key.ID, false)
	if err != nil {
		t.Fatalf("ListKeyServiceModelBindings(onlyEnabled=false): %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("onlyEnabled=false len = %d, want 2", len(all))
	}

	onlyEnabled, err := store.ListKeyServiceModelBindings(ctx, key.ID, true)
	if err != nil {
		t.Fatalf("ListKeyServiceModelBindings(onlyEnabled=true): %v", err)
	}
	if len(onlyEnabled) != 1 || onlyEnabled[0].ServiceModelID != enabled.ID {
		t.Fatalf("onlyEnabled=true = %+v, want only service model %d", onlyEnabled, enabled.ID)
	}
}

// 通配哨兵独占：0 不能与正 ID 混用，也不能重复；校验失败时密钥行不落库。
func TestCreateAPIKey_AllModelsBindingExclusive(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	owner := mustCreateUser(t, store, "owner")
	svc := mustCreateServiceModel(t, store, "Exclusive-Downstream")

	tests := []struct {
		name     string
		bindings []uint
		wantErr  string
	}{
		{name: "zero-with-positive", bindings: []uint{0, svc.ID}, wantErr: "service_model_id 0 must be exclusive"},
		{name: "duplicate-zero", bindings: []uint{0, 0}, wantErr: "duplicate service model binding: service_model_id 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, plain := newAPIKey(t, owner.ID)
			err := store.CreateAPIKeyWithServiceModels(ctx, key, tt.bindings)
			if err == nil {
				t.Fatalf("CreateAPIKeyWithServiceModels(%s) succeeded, want error", tt.name)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %q, want containing %q", err.Error(), tt.wantErr)
			}
			if !model.IsValidationError(err) {
				t.Fatalf("err = %v, want a validation error (HTTP 400)", err)
			}
			if _, err := store.GetAPIKeyByTokenHash(ctx, model.HashToken(plain)); !model.IsNotFound(err) {
				t.Fatalf("rejected key should not be persisted: err = %v", err)
			}
		})
	}
}

// []uint{0} 表示「所有模型」：落库一条哨兵行，JOIN 出的展示视图不含哨兵项。
func TestCreateAPIKey_WithAllModelsBinding(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	owner := mustCreateUser(t, store, "owner")
	key, _ := mustCreateAPIKey(t, store, owner.ID, 0)

	has, err := store.HasAllModelsBinding(ctx, key.ID)
	if err != nil {
		t.Fatalf("HasAllModelsBinding: %v", err)
	}
	if !has {
		t.Fatal("HasAllModelsBinding = false, want true")
	}

	infos, err := store.ListKeyServiceModelBindings(ctx, key.ID, false)
	if err != nil {
		t.Fatalf("ListKeyServiceModelBindings: %v", err)
	}
	if len(infos) != 0 {
		t.Fatalf("bindings = %+v, want none (sentinel has no JOIN row)", infos)
	}
}

// ListAllModelsBindingKeyIDs 一次查回持有哨兵的密钥；空入参返回空 map。
func TestListAllModelsBindingKeyIDs(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	owner := mustCreateUser(t, store, "owner")
	svc := mustCreateServiceModel(t, store, "Bound-Downstream")
	wildcard, _ := mustCreateAPIKey(t, store, owner.ID, 0)
	bound, _ := mustCreateAPIKey(t, store, owner.ID, svc.ID)

	got, err := store.ListAllModelsBindingKeyIDs(ctx, []uint{wildcard.ID, bound.ID})
	if err != nil {
		t.Fatalf("ListAllModelsBindingKeyIDs: %v", err)
	}
	if len(got) != 1 || !got[wildcard.ID] {
		t.Fatalf("ListAllModelsBindingKeyIDs = %+v, want only key %d", got, wildcard.ID)
	}

	empty, err := store.ListAllModelsBindingKeyIDs(ctx, nil)
	if err != nil {
		t.Fatalf("ListAllModelsBindingKeyIDs(nil): %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("ListAllModelsBindingKeyIDs(nil) = %+v, want empty map", empty)
	}
}

// ListServiceModelIDsByOwner 的用户级范围并集不含通配哨兵 0。
func TestListServiceModelIDsByOwner_ExcludesAllModels(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	owner := mustCreateUser(t, store, "owner")
	svc := mustCreateServiceModel(t, store, "Owner-Downstream")
	mustCreateAPIKey(t, store, owner.ID, 0)
	mustCreateAPIKey(t, store, owner.ID, svc.ID)

	ids, err := store.ListServiceModelIDsByOwner(ctx, owner.ID)
	if err != nil {
		t.Fatalf("ListServiceModelIDsByOwner: %v", err)
	}
	if len(ids) != 1 || ids[0] != svc.ID {
		t.Fatalf("ListServiceModelIDsByOwner = %+v, want only %d", ids, svc.ID)
	}
}
