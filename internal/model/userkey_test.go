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

// BYOK（用户自备 Key）已整体退役：模型行、绑定行的密钥列连同 user_key_required 一起删除，
// 上游密钥只剩「凭据首条 header 密钥」一条通道。本文件保留退役后仍然成立的两条不变量：
//
//   1. 同一模型被多个密钥绑定时，解析出的上游密钥只来自模型引用的凭据，与密钥身份无关；
//   2. 旧绑定行不再携带任何密钥，因此「绑定级密钥」不可能进入解析结果。
//
// 其余 BYOK 专属用例（缺密钥阻断解析、绑定密钥落库加密、has_key 视图）所断言的对象已不存在，
// 无法构造，随 Task 12 删除旧绑定表时一并移除。

import (
	"testing"

	"aigate/internal/model"
)

func bindingWithKey(aiModelID uint, role string, sortOrder int, _ string) model.APIKeyModel {
	return binding(aiModelID, role, sortOrder)
}

// TestResolveModelForKey_KeysShareCredentialSecret 覆盖两个密钥绑定同一模型时，
// 解析出的上游密钥都等于该模型引用凭据的首条 header 密钥（与密钥身份无关）。
func TestResolveModelForKey_KeysShareCredentialSecret(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	owner := mustCreateUser(t, store, "cred-owner")
	cred := mustCreateCredential(t, store, "cred", "sk-shared")
	_, m := mustModelWithCredential(t, store, "gw-model", cred.ID)

	keyA, _ := mustCreateAPIKey(t, store, owner.ID, bindingWithKey(m.ID, model.ModelRolePrimary, 0, "ignored-a"))
	keyB, _ := mustCreateAPIKey(t, store, owner.ID, bindingWithKey(m.ID, model.ModelRolePrimary, 1, "ignored-b"))

	ra, err := store.ResolveModelForKey(ctx, keyA, "")
	if err != nil {
		t.Fatalf("resolve key A: %v", err)
	}
	rb, err := store.ResolveModelForKey(ctx, keyB, "")
	if err != nil {
		t.Fatalf("resolve key B: %v", err)
	}
	if ra.APIKey != "sk-shared" {
		t.Errorf("key A resolved APIKey = %q, want sk-shared", ra.APIKey)
	}
	if rb.APIKey != "sk-shared" {
		t.Errorf("key B resolved APIKey = %q, want sk-shared", rb.APIKey)
	}
}

// TestResolveModelForKey_NoCredentialYieldsEmptyKey 覆盖未引用凭据的模型解析出空串：
// 模型行已没有可回退的自带密钥，本地上游可以不带鉴权。
func TestResolveModelForKey_NoCredentialYieldsEmptyKey(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	owner := mustCreateUser(t, store, "missing-owner")
	m := mustCreateProviderModel(t, store, "gw-missing")

	key, _ := mustCreateAPIKey(t, store, owner.ID, binding(m.ID, model.ModelRolePrimary, 0))

	got, err := store.ResolveModelForKey(ctx, key, "")
	if err != nil {
		t.Errorf("unnamed resolve err = %v, want success", err)
	} else if got.APIKey != "" {
		t.Errorf("unnamed resolve APIKey = %q, want empty", got.APIKey)
	}
	named, err := store.ResolveModelForKey(ctx, key, "gw-missing")
	if err != nil {
		t.Errorf("named resolve err = %v, want success", err)
	} else if named.APIKey != "" {
		t.Errorf("named resolve APIKey = %q, want empty", named.APIKey)
	}
}
