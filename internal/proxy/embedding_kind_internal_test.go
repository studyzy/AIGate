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

// 本文件钉住嵌入入口的 IngressKind 三分类：候选过滤与 fallback 解析都按入口
// 协议族（chat / decision / embedding）互斥过滤，嵌入入口只认嵌入协议候选。

import (
	"context"
	"testing"

	"aigate/internal/model"
)

func TestResolveFallbacksThreadsEmbeddingKind(t *testing.T) {
	store := newFallbackKindStore(t)
	ctx := context.Background()

	embed := &model.AIModel{
		Provider: "mock-provider", ModelID: "embed-up", ModelName: "embed-up",
		URL: "http://127.0.0.1:1/v1", ProtocolType: model.ModelTypeEmbeddings,
		QuotaDay: -1, Enabled: true,
	}
	if err := store.CreateProviderModel(ctx, embed); err != nil {
		t.Fatalf("create embedding model: %v", err)
	}
	down := &model.AIModel{Name: "down-embed", Enabled: true, RoutingStrategy: "simple-shuffle", RoutingStrategyArgs: "{}"}
	if err := store.CreateServiceModel(ctx, down); err != nil {
		t.Fatalf("create down model: %v", err)
	}
	if err := store.CreateAIModelTarget(ctx, &model.AIModelTarget{
		RouterID: down.ID, UpstreamID: embed.ID, Scope: model.RouterScopeGlobal, Enabled: true,
	}); err != nil {
		t.Fatalf("create target: %v", err)
	}
	key := &model.APIKey{Name: "fallback-embed-key", UserID: 1, Enabled: true}
	if err := store.CreateAPIKeyWithServiceModels(ctx, key, nil); err != nil {
		t.Fatalf("create api key: %v", err)
	}

	h := &Handler{store: store, usage: NewUsageWriter(store, 1, nil)}
	primary := &model.Resolved{
		ProviderModelID: 999, ModelID: "primary", ModelType: model.ModelTypeEmbeddings,
		ServiceModelID: down.ID + 100, ServiceModelName: "outer-embed",
		Candidates: []model.Candidate{
			{ProviderModelID: 999, ModelID: "primary", ModelType: model.ModelTypeEmbeddings},
			{ProviderModelID: down.ID, DownstreamID: down.ID, IsDownstream: true},
		},
	}
	body := map[string]any{"input": "hello"}

	chat := h.resolveFallbacks(ctx, key, primary, body, KindChat)
	if len(chat) != 0 {
		t.Fatalf("KindChat fallbacks = %+v, want none (embedding candidate filtered out)", chat)
	}
	emb := h.resolveFallbacks(ctx, key, primary, body, KindEmbedding)
	if len(emb) != 1 || emb[0].ModelID != "embed-up" {
		t.Fatalf("KindEmbedding fallbacks = %+v, want the embedding model resolved through the down candidate", emb)
	}
}

func TestCandidatesKindInfersEmbedding(t *testing.T) {
	pool := []model.Candidate{{ProviderModelID: 1, ModelType: model.ModelTypeEmbeddings}}
	if got := candidatesKind(pool); got != KindEmbedding {
		t.Fatalf("candidatesKind(embedding pool) = %v, want KindEmbedding", got)
	}
	chat := []model.Candidate{{ProviderModelID: 1, ModelType: model.ModelTypeOpenAI}}
	if got := candidatesKind(chat); got != KindChat {
		t.Fatalf("candidatesKind(chat pool) = %v, want KindChat", got)
	}
}

func TestCandidatesForKindExcludesEmbeddingOnChat(t *testing.T) {
	pool := []model.Candidate{
		{ProviderModelID: 1, ModelType: model.ModelTypeOpenAI},
		{ProviderModelID: 2, ModelType: model.ModelTypeEmbeddings},
		{ProviderModelID: 3, ModelType: model.ModelTypeDecisions},
	}
	chat := candidatesForKind(pool, KindChat)
	if len(chat) != 1 || chat[0].ProviderModelID != 1 {
		t.Fatalf("KindChat candidates = %+v, want only the chat model", chat)
	}
	emb := candidatesForKind(pool, KindEmbedding)
	if len(emb) != 1 || emb[0].ProviderModelID != 2 {
		t.Fatalf("KindEmbedding candidates = %+v, want only the embedding model", emb)
	}
}
