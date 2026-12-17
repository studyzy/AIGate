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

// TestResolveUpstreamByIDRejectsDownstream 钉住 ResolveUpstreamByID 只接受 model_type='up' 的行：
// 命中 down 行（或不存在）必须返回 ErrNotUpstreamModel，而不是把 down 行当成上游目标装配。
//
// 上下文：合并 ai_model 后 ID 开始互相污染（down 行与 up 行共用一个自增序列），
// 调用方拿空闲 ID 去解析时必须明确报错而不能静默取错行。
func TestResolveUpstreamByIDRejectsDownstream(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	down := mustCreateServiceModel(t, store, "downstream-reject")

	if _, err := store.ResolveUpstreamByID(ctx, down.ID); !errors.Is(err, model.ErrNotUpstreamModel) {
		t.Fatalf("ResolveUpstreamByID(down %d) error = %v, want ErrNotUpstreamModel", down.ID, err)
	}

	// 不存在的 ID 也不得成功。
	if _, err := store.ResolveUpstreamByID(ctx, 999999); err == nil {
		t.Fatal("ResolveUpstreamByID(missing) 应返回错误")
	}

	// 正向对照：up 行可以正常解析（带凭据）。
	cred := mustCreateCredential(t, store, "resolve-cred", "sk-resolve-upstream")
	up := newTestProviderModel("upstream-resolve")
	up.CredentialID = cred.ID
	if err := store.CreateProviderModel(ctx, up); err != nil {
		t.Fatalf("create provider model: %v", err)
	}
	res, err := store.ResolveUpstreamByID(ctx, up.ID)
	if err != nil {
		t.Fatalf("ResolveUpstreamByID(up %d): %v", up.ID, err)
	}
	if res.ProviderModelID != up.ID || res.APIKey != "sk-resolve-upstream" {
		t.Fatalf("Resolved = %+v, want up %d 与凭据明文", res, up.ID)
	}
}
