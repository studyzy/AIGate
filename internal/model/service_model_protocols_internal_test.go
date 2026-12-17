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

// 白盒单测：ServiceModelProtocols 的批量查询口径——只算 up 候选、down 候选与无候选不计、
// 重复协议去重、空 ID 列表不发查询。

import (
	"context"
	"sort"
	"testing"
)

func TestServiceModelProtocols(t *testing.T) {
	store := newInternalTestStore(t)
	ctx := context.Background()

	up := func(modelID, protocol string) *AIModel {
		m := &AIModel{Provider: "p", ModelID: modelID, URL: "http://u/v1", ProtocolType: protocol, Enabled: true, QuotaDay: -1}
		if err := store.CreateProviderModel(ctx, m); err != nil {
			t.Fatalf("create upstream %q: %v", modelID, err)
		}
		return m
	}
	svc := func(name string) *AIModel {
		s := &AIModel{Name: name, Enabled: true, RoutingStrategy: "decision", RoutingStrategyArgs: "{}"}
		if err := store.CreateServiceModel(ctx, s); err != nil {
			t.Fatalf("create service model %q: %v", name, err)
		}
		return s
	}
	link := func(routerID, upstreamID uint) {
		if err := store.CreateAIModelTarget(ctx, &AIModelTarget{
			RouterID: routerID, UpstreamID: upstreamID, Scope: RouterScopeGlobal, Enabled: true,
		}); err != nil {
			t.Fatalf("create target: %v", err)
		}
	}

	chat := up("chat-up", ModelTypeOpenAI)
	decision := up("decision-up", ModelTypeDecisions)
	systemone := up("systemone-up", ModelTypeSystemOne)
	embedding := up("embedding-up", ModelTypeEmbeddings)

	mixed := svc("mixed")
	link(mixed.ID, decision.ID)
	link(mixed.ID, embedding.ID)
	link(mixed.ID, chat.ID)
	other := svc("other")
	link(other.ID, decision.ID)

	onlyDecision := svc("only-decision")
	link(onlyDecision.ID, systemone.ID)

	empty := svc("empty")

	nested := svc("nested")
	link(nested.ID, mixed.ID) // down 候选（递归路由）不承载协议族，不计入

	got, err := store.ServiceModelProtocols(ctx, []uint{mixed.ID, onlyDecision.ID, empty.ID, nested.ID})
	if err != nil {
		t.Fatalf("ServiceModelProtocols: %v", err)
	}
	want := map[uint][]string{
		mixed.ID:        {ModelTypeOpenAI, ModelTypeDecisions, ModelTypeEmbeddings},
		onlyDecision.ID: {ModelTypeSystemOne},
	}
	for id, protocols := range want {
		sort.Strings(protocols)
		got[id] = append([]string(nil), got[id]...)
		sort.Strings(got[id])
	}
	if len(got) != len(want) {
		t.Fatalf("result = %+v, want keys %v only", got, want)
	}
	for id, protocols := range want {
		if len(got[id]) != len(protocols) {
			t.Fatalf("protocols[%d] = %v, want %v", id, got[id], protocols)
		}
		for i := range protocols {
			if got[id][i] != protocols[i] {
				t.Fatalf("protocols[%d] = %v, want %v", id, got[id], protocols)
			}
		}
	}

	none, err := store.ServiceModelProtocols(ctx, nil)
	if err != nil {
		t.Fatalf("ServiceModelProtocols(nil): %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("nil ids = %+v, want empty", none)
	}
}
