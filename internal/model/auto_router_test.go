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

// ListKeyCandidates 的候选口径必须与 /v1/models 的可见集一致（见 design §7.1）：
// 只含已启用的模型，按 sort_order 升序。
func TestListKeyCandidates_MatchesVisibleSet(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	owner := mustCreateUser(t, store, "owner")

	primary := mustCreateProviderModel(t, store, "primary-model")
	cheap := mustCreateProviderModel(t, store, "cheap-model")

	// 已禁用：两侧都不该出现。
	disabled := mustCreateProviderModel(t, store, "disabled-model")
	if _, err := store.UpdateProviderModel(ctx, disabled.ID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable model: %v", err)
	}

	// 已启用但没有任何凭据：仍是可解析候选（CredentialID=0 表示本地上游无需鉴权），
	// 因此必须进候选池——「缺凭据」不再是候选池的过滤条件。
	needsKey := newTestProviderModel("no-credential-model")
	if err := store.CreateProviderModel(ctx, needsKey); err != nil {
		t.Fatalf("create credential-less model: %v", err)
	}

	key, _ := mustCreateAPIKey(t, store, owner.ID,
		binding(cheap.ID, model.ModelRoleFallback, 5),
		binding(primary.ID, model.ModelRolePrimary, 0),
		binding(disabled.ID, model.ModelRoleFallback, 9),
		binding(needsKey.ID, model.ModelRoleFallback, 6),
	)

	cands, err := store.ListKeyCandidates(ctx, key.ID)
	if err != nil {
		t.Fatalf("ListKeyCandidates: %v", err)
	}

	var got []string
	for _, c := range cands {
		got = append(got, c.ModelID)
	}
	// sort_order 升序：0(primary) → 5(cheap) → 6(no-credential)。
	want := []string{"primary-model", "cheap-model", "no-credential-model"}
	if len(got) != len(want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("candidates = %v, want %v", got, want)
		}
	}

	// 与 /v1/models 的可见集逐条对齐（这是本函数存在的理由）。
	infos, err := store.ListKeyModels(ctx, key.ID, true)
	if err != nil {
		t.Fatalf("ListKeyModels: %v", err)
	}
	if len(infos) != len(cands) {
		t.Fatalf("ListKeyModels returned %d, ListKeyCandidates returned %d; pools must agree",
			len(infos), len(cands))
	}
	for i := range infos {
		if infos[i].AIModelID != cands[i].ProviderModelID {
			t.Fatalf("pool mismatch at %d: models api %d, candidates %d",
				i, infos[i].AIModelID, cands[i].ProviderModelID)
		}
	}

	// 候选必须带上比价与协议判断所需的字段。
	if cands[0].ModelType == "" {
		t.Fatal("candidate ModelType should be populated")
	}
}

// 引用凭据的模型同样进候选池（凭据是否可用只在解析时判定，不进候选池口径）。
func TestListKeyCandidates_IncludesCredentialModel(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	owner := mustCreateUser(t, store, "owner")
	primary := mustCreateProviderModel(t, store, "primary-model")

	withCred := newTestProviderModel("with-credential-model")
	if err := store.CreateProviderModel(ctx, withCred); err != nil {
		t.Fatalf("create credential model: %v", err)
	}

	key, _ := mustCreateAPIKey(t, store, owner.ID,
		binding(primary.ID, model.ModelRolePrimary, 0),
		binding(withCred.ID, model.ModelRoleFallback, 3),
	)

	cands, err := store.ListKeyCandidates(ctx, key.ID)
	if err != nil {
		t.Fatalf("ListKeyCandidates: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("candidates = %d, want 2", len(cands))
	}
}

// 兜底必须显式解析 primary：ResolveModelForKey 收到 "auto" 会返回 ErrModelNotBound，
// 不能用请求里的模型名去兜底（见 design §7.5）。
func TestResolvePrimaryForKey_IgnoresRequestedName(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	owner := mustCreateUser(t, store, "owner")
	primary := mustCreateProviderModel(t, store, "primary-model")
	cheap := mustCreateProviderModel(t, store, "cheap-model")
	key, _ := mustCreateAPIKey(t, store, owner.ID,
		binding(primary.ID, model.ModelRolePrimary, 0),
		binding(cheap.ID, model.ModelRoleFallback, 5),
	)

	// 前置：用请求名 "auto" 直接解析会失败，所以兜底不能走这条路。
	if _, err := store.ResolveModelForKey(ctx, key, "auto"); err == nil {
		t.Fatal("resolving the literal name auto should fail, making it unusable as a fallback")
	}

	got, err := store.ResolvePrimaryForKey(ctx, key)
	if err != nil {
		t.Fatalf("ResolvePrimaryForKey: %v", err)
	}
	if got.ModelID != "primary-model" {
		t.Fatalf("ModelID = %q, want primary-model", got.ModelID)
	}
}
