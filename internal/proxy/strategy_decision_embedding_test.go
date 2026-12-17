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

// 本文件钉住决策策略对非 chat 请求（嵌入请求）的处理：不调用决策模型，
// 直接按候选顺序返回首个候选（嵌入请求没有 messages/LastUser）。

import (
	"context"
	"testing"
	"time"

	"aigate/internal/model"
)

type panickingDecider struct{ called bool }

func (d *panickingDecider) Decide(
	ctx context.Context, serviceModelID, decisionModelID uint,
	state string, options []DecisionOption, timeout time.Duration,
) (string, error) {
	d.called = true
	panic("decision model must not be called for non-chat (embedding) requests")
}

func TestDecisionStrategySkipsLLMForEmbeddingRequest(t *testing.T) {
	decider := &panickingDecider{}
	cands := []model.Candidate{
		{ProviderModelID: 1, ModelID: "embed-a", ModelType: model.ModelTypeEmbeddings},
		{ProviderModelID: 2, ModelID: "embed-b", ModelType: model.ModelTypeEmbeddings},
	}
	in := RouteInput{
		Candidates: cands,
		Request:    requestShape(map[string]any{"input": "hello"}),
		Now:        time.Now(),
	}
	got, err := decisionStrategy{}.Select(context.Background(), []byte(`{}`), in, StrategyDeps{Decide: decider})
	if err != nil {
		t.Fatalf("Select err = %v", err)
	}
	if decider.called {
		t.Fatal("decision model was called for an embedding request")
	}
	if got.ProviderModelID != 1 {
		t.Fatalf("ProviderModelID = %d, want first candidate 1", got.ProviderModelID)
	}
	if got.Cause != "non-chat request" {
		t.Fatalf("Cause = %q, want non-chat request", got.Cause)
	}
}
