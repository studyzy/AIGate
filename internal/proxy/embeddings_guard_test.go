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

// 本文件钉住协议族守卫：chat/Responses/决策入口拒绝嵌入模型，且不发出上游请求。

import (
	"net/http"
	"strings"
	"testing"

	"aigate/internal/model"
)

// newEmbeddingGuardEnv 构造一个绑定嵌入模型（openai-embeddings）的密钥。
func newEmbeddingGuardEnv(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t, respondConstantJSON(http.StatusOK, `{"object":"list","data":[]}`))
	m := newProviderModel("up-embed", e.upstream.URL+"/v1")
	m.ProtocolType = model.ModelTypeEmbeddings
	m.BillingMode = model.BillingModeInputOnly
	mustCreateProviderModel(t, e.store, m)
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
	return e, token
}

func postJSON(t *testing.T, e *env, path, token, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	return resp
}

func TestChatIngressRejectsEmbeddingModel(t *testing.T) {
	e, token := newEmbeddingGuardEnv(t)

	resp := postJSON(t, e, "/v1/chat/completions", token,
		`{"model":"up-embed","messages":[{"role":"user","content":"hi"}]}`)
	assertStatus(t, resp, http.StatusBadRequest)
	out := readBody(t, resp)
	if !strings.Contains(out, "no available upstream model") {
		t.Fatalf("body = %s, want guard message", out)
	}
	if e.rec.Calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0", e.rec.Calls())
	}
}

func TestResponsesIngressRejectsEmbeddingModel(t *testing.T) {
	e, token := newEmbeddingGuardEnv(t)

	resp := postJSON(t, e, "/v1/responses", token, `{"model":"up-embed","input":"hi"}`)
	assertStatus(t, resp, http.StatusBadRequest)
	out := readBody(t, resp)
	if !strings.Contains(out, "no available upstream model") {
		t.Fatalf("body = %s, want guard message", out)
	}
	if e.rec.Calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0", e.rec.Calls())
	}
}

func TestDecisionIngressRejectsEmbeddingModel(t *testing.T) {
	e, token := newEmbeddingGuardEnv(t)

	resp := postJSON(t, e, "/v1/decisions", token,
		`{"model":"up-embed","input":"hello","questions":[{"type":"predicate","name":"reachable","instructions":"Is it reachable?"}]}`)
	assertStatus(t, resp, http.StatusBadRequest)
	out := readBody(t, resp)
	if !strings.Contains(out, "no available upstream model") {
		t.Fatalf("body = %s, want decisions guard message", out)
	}
	if e.rec.Calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0", e.rec.Calls())
	}
}
