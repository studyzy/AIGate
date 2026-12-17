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

package proxy_test

// 本文件钉住路由决策模型（decision_model_id）的运行时协议校验：
// decision_model_id 指向 ai_model 行，只有 up 且 protocol_type 是决策协议的行才能被 Decide 调用；
// 非决策协议（chat）或 down 行必须返回明确的协议错误，而不是把上游错误文案漏出来。

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"aigate/internal/model"
	"aigate/internal/proxy"
)

// wantDecideProtocolMsg 是设计评审口径规定的 400 文案。
const wantDecideProtocolMsg = "decision model is not a decision-protocol model"

func assertDecideRejectsNonDecision(t *testing.T, handler *proxy.Handler, modelID uint) {
	t.Helper()
	_, err := handler.Decide(t.Context(), 0, modelID, "state",
		[]proxy.DecisionOption{{Value: "x", Description: "choice x"}}, time.Second)
	if err == nil || !strings.Contains(err.Error(), wantDecideProtocolMsg) {
		t.Fatalf("Decide(decision_model_id=%d) error = %v, want %q", modelID, err, wantDecideProtocolMsg)
	}
}

// TestDecideRejectsChatProtocolModel：chat 协议（up 行）不能当决策模型。
func TestDecideRejectsChatProtocolModel(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))

	// newProviderModel 默认 protocol_type=openai-completions（chat 协议）。
	pm := mustCreateProviderModel(t, e.store, newProviderModel("up-chat", e.upstream.URL+"/v1"))
	assertDecideRejectsNonDecision(t, e.handler, pm.ID)
}

// TestDecideRejectsDownstreamModel：down 行没有 protocol_type，不能当决策模型（当前不支持）。
func TestDecideRejectsDownstreamModel(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))

	down := mustCreateServiceModel(t, e.store, "down-decide-candidate")
	assertDecideRejectsNonDecision(t, e.handler, down.ID)
}

// TestDecideAcceptsDecisionProtocolModel：决策协议 up 行可以正常调用（正向对照）。
func TestDecideAcceptsDecisionProtocolModel(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK,
		`{"model":"decider","answers":[{"type":"choice","name":"auto","choice":"x"}]}`))
	m := newProviderModel("up-decider", e.upstream.URL+"/v1")
	m.ProtocolType = model.ModelTypeDecisions
	m.BillingMode = model.BillingModeInputOnly
	pm := mustCreateProviderModel(t, e.store, m)

	choice, err := e.handler.Decide(t.Context(), 0, pm.ID, "state",
		[]proxy.DecisionOption{{Value: "x", Description: "choice x"}}, time.Second)
	if err != nil {
		t.Fatalf("Decide(decision protocol model) error = %v", err)
	}
	if choice != "x" {
		t.Fatalf("choice = %q, want x", choice)
	}
}

// TestDecideUnknownModel：不存在的模型 ID 返回 NotFound，而不是协议错误。
func TestDecideUnknownModel(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))

	_, err := e.handler.Decide(t.Context(), 0, 999999, "state",
		[]proxy.DecisionOption{{Value: "x", Description: "choice x"}}, time.Second)
	if err == nil {
		t.Fatal("Decide(missing) 应返回错误")
	}
	if !model.IsNotFound(err) {
		t.Fatalf("Decide(missing) error = %v, want a not-found error", err)
	}
	if strings.Contains(err.Error(), wantDecideProtocolMsg) {
		t.Fatalf("Decide(missing) error = %v, must not be the protocol-mismatch message", err)
	}
}
