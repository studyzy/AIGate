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
	"testing"

	"aigate/internal/model"
)

// 本文件覆盖**旧**密钥绑定池的取数口径（ResolveFallbacksForKey）：
// 只取 role=fallback、只取已启用模型、跳过缺绑定密钥的 user_key_required 模型、按 sort_order 升序。
//
// 数据面的 fallback 链已改为取本次解析出的候选集（`Resolved.Candidates`，由 `MatchTargets`
// 按 (priority, provider_model_id) 产出），不再经过本函数；旧的 api_key_models 绑定池与
// 本文件所述口径随 Task 12 一并删除。在此之前保留这些用例，钉住过渡期仍可调用的旧入口。

// TestResolveFallbacksForKey_OrderAndRoles 断言候选只含 fallback 角色、按 sort_order 升序。
func TestResolveFallbacksForKey_OrderAndRoles(t *testing.T) {
	store := newTestStore(t)
	owner := mustCreateUser(t, store, "owner")
	primary := mustCreateProviderModel(t, store, "primary-model")
	second := mustCreateProviderModel(t, store, "second-model")
	third := mustCreateProviderModel(t, store, "third-model")

	// 故意乱序写入，断言输出按 sort_order 而不是按写入顺序或模型 ID。
	key, _ := mustCreateAPIKey(t, store, owner.ID,
		binding(third.ID, model.ModelRoleFallback, 30),
		binding(primary.ID, model.ModelRolePrimary, 0),
		binding(second.ID, model.ModelRoleFallback, 10),
	)

	got, err := store.ResolveFallbacksForKey(testCtx(), key)
	if err != nil {
		t.Fatalf("resolve fallbacks: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("fallbacks = %d, want 2 (primary must be excluded)", len(got))
	}
	if got[0].ModelID != "second-model" || got[1].ModelID != "third-model" {
		t.Fatalf("order = %s, %s; want second-model, third-model", got[0].ModelID, got[1].ModelID)
	}
}

// TestResolveFallbacksForKey_SkipsDisabled 断言已禁用的模型不进候选链。
func TestResolveFallbacksForKey_SkipsDisabled(t *testing.T) {
	store := newTestStore(t)
	owner := mustCreateUser(t, store, "owner")
	primary := mustCreateProviderModel(t, store, "primary-model")
	disabled := mustCreateProviderModel(t, store, "disabled-model")
	if _, err := store.UpdateProviderModel(testCtx(), disabled.ID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable model: %v", err)
	}

	key, _ := mustCreateAPIKey(t, store, owner.ID,
		binding(primary.ID, model.ModelRolePrimary, 0),
		binding(disabled.ID, model.ModelRoleFallback, 1),
	)

	got, err := store.ResolveFallbacksForKey(testCtx(), key)
	if err != nil {
		t.Fatalf("resolve fallbacks: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("fallbacks = %d, want 0 (disabled model must be skipped)", len(got))
	}
}

// TestResolveFallbacksForKey_SkipsDisabledCredential 断言引用凭据不可用的模型被跳过，
// 而不是让整条链失败（放进链里只会让请求在网关内部报错）。
func TestResolveFallbacksForKey_SkipsDisabledCredential(t *testing.T) {
	store := newTestStore(t)
	owner := mustCreateUser(t, store, "owner")
	primary := mustCreateProviderModel(t, store, "primary-model")
	badCred := mustCreateCredential(t, store, "disabled-cred", "sk-disabled")
	badCredModel := mustCreateProviderModel(t, store, "disabled-cred-model")
	if _, err := store.UpdateProviderModel(testCtx(), badCredModel.ID, map[string]any{
		"credential_id": badCred.ID,
	}); err != nil {
		t.Fatalf("set credential_id: %v", err)
	}
	if _, err := store.UpdateCredential(testCtx(), badCred.ID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable credential: %v", err)
	}
	usable := mustCreateProviderModel(t, store, "usable-model")

	key, _ := mustCreateAPIKey(t, store, owner.ID,
		binding(primary.ID, model.ModelRolePrimary, 0),
		binding(badCredModel.ID, model.ModelRoleFallback, 1), // 凭据禁用 → 不可解析
		binding(usable.ID, model.ModelRoleFallback, 2),
	)

	got, err := store.ResolveFallbacksForKey(testCtx(), key)
	if err != nil {
		t.Fatalf("resolve fallbacks: %v", err)
	}
	if len(got) != 1 || got[0].ModelID != "usable-model" {
		t.Fatalf("fallbacks = %+v, want only usable-model", got)
	}
}

// TestResolveFallbacksForKey_NoFallbackBindings 断言只有 primary 时返回空切片（不是 nil 报错）。
func TestResolveFallbacksForKey_NoFallbackBindings(t *testing.T) {
	store := newTestStore(t)
	owner := mustCreateUser(t, store, "owner")
	primary := mustCreateProviderModel(t, store, "primary-model")
	key, _ := mustCreateAPIKey(t, store, owner.ID, binding(primary.ID, model.ModelRolePrimary, 0))

	got, err := store.ResolveFallbacksForKey(testCtx(), key)
	if err != nil {
		t.Fatalf("resolve fallbacks: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("fallbacks = %d, want 0", len(got))
	}
}
