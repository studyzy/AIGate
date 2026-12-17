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

package proxy

// 本文件钉住 fallback 的 down 候选解析会收到入口的 IngressKind（而不是写死 KindChat）：
// down 候选的候选集按该 kind 过滤，所以决策入口下只认决策协议候选、chat 入口下不认。

import (
	"context"
	"path/filepath"
	"testing"

	"aigate/internal/model"
)

func newFallbackKindStore(t *testing.T) *model.Store {
	t.Helper()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "fallback-kind.db"))
	if err != nil {
		t.Fatalf("open fallback kind store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate fallback kind store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// TestResolveFallbacksThreadsIngressKind：同一个 down 候选（唯一候选是决策协议模型），
// KindDecision 能解析出来、KindChat 被 candidatesForKind 过滤成不可解析（候选集为空 → 跳过）。
func TestResolveFallbacksThreadsIngressKind(t *testing.T) {
	store := newFallbackKindStore(t)
	ctx := context.Background()

	decider := &model.AIModel{
		Provider: "mock-provider", ModelID: "decider-up", ModelName: "decider-up",
		URL: "http://127.0.0.1:1/v1", ProtocolType: model.ModelTypeDecisions,
		QuotaDay: -1, Enabled: true,
	}
	if err := store.CreateProviderModel(ctx, decider); err != nil {
		t.Fatalf("create decision model: %v", err)
	}
	down := &model.AIModel{Name: "down-kind", Enabled: true, RoutingStrategy: "simple-shuffle", RoutingStrategyArgs: "{}"}
	if err := store.CreateServiceModel(ctx, down); err != nil {
		t.Fatalf("create down model: %v", err)
	}
	if err := store.CreateAIModelTarget(ctx, &model.AIModelTarget{
		RouterID: down.ID, UpstreamID: decider.ID, Scope: model.RouterScopeGlobal, Enabled: true,
	}); err != nil {
		t.Fatalf("create target: %v", err)
	}
	key := &model.APIKey{Name: "fallback-kind-key", UserID: 1, Enabled: true}
	if err := store.CreateAPIKeyWithServiceModels(ctx, key, nil); err != nil {
		t.Fatalf("create api key: %v", err)
	}

	h := &Handler{store: store, usage: NewUsageWriter(store, 1, nil)}
	primary := &model.Resolved{
		ProviderModelID: 999, ModelID: "primary", ModelType: model.ModelTypeOpenAI,
		ServiceModelID: down.ID + 100, ServiceModelName: "outer-svc",
		Candidates: []model.Candidate{
			{ProviderModelID: 999, ModelID: "primary", ModelType: model.ModelTypeOpenAI},
			{ProviderModelID: down.ID, DownstreamID: down.ID, IsDownstream: true},
		},
	}
	body := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}

	chat := h.resolveFallbacks(ctx, key, primary, body, KindChat)
	if len(chat) != 0 {
		t.Fatalf("KindChat fallbacks = %+v, want none (decision-protocol candidate filtered out)", chat)
	}
	decision := h.resolveFallbacks(ctx, key, primary, body, KindDecision)
	if len(decision) != 1 || decision[0].ModelID != "decider-up" {
		t.Fatalf("KindDecision fallbacks = %+v, want the decision model resolved through the down candidate", decision)
	}
}
