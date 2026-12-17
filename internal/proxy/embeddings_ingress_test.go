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

// 本文件钉住嵌入入口 POST /v1/embeddings：转发、响应回显、协议守卫、错误透传与记账口径。

import (
	"net/http"
	"strings"
	"testing"

	"aigate/internal/model"
)

const embeddingUpstreamReply = `{"object":"list","data":[{"object":"embedding","embedding":[0.1,0.2],"index":0}],"model":"up-embed","usage":{"prompt_tokens":5,"total_tokens":5}}`

// newEmbeddingIngressEnv 构造一个绑定嵌入模型的后端：上游 openai-embeddings + 下游名 up-embed + 密钥。
func newEmbeddingIngressEnv(t *testing.T, respond func(http.ResponseWriter, *http.Request)) (*env, string) {
	t.Helper()
	e := newEnv(t, respond)
	m := newProviderModel("up-embed", e.upstream.URL+"/v1")
	m.ProtocolType = model.ModelTypeEmbeddings
	m.BillingMode = model.BillingModeInputOnly
	mustCreateProviderModel(t, e.store, m)
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
	return e, token
}

func postEmbeddings(t *testing.T, e *env, token, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.server.URL+"/v1/embeddings", strings.NewReader(body))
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

func TestEmbeddingsIngressForwardsAndEchoesDownstreamName(t *testing.T) {
	e, token := newEmbeddingIngressEnv(t, respondConstantJSON(http.StatusOK, embeddingUpstreamReply))

	resp := postEmbeddings(t, e, token, `{"model":"up-embed","input":"hello"}`)
	assertStatus(t, resp, http.StatusOK)
	out := readBody(t, resp)
	if !strings.Contains(out, `"model":"up-embed"`) {
		t.Fatalf("response must echo downstream model name: %s", out)
	}
	if !strings.Contains(out, `"embedding":[0.1,0.2]`) {
		t.Fatalf("response must carry upstream embeddings verbatim: %s", out)
	}
	if got := e.rec.Path(); got != "/v1/embeddings" {
		t.Fatalf("upstream path = %q, want /v1/embeddings", got)
	}
	if got := e.rec.Body()["model"]; got != "up-embed" {
		t.Fatalf("upstream model = %v, want up-embed", got)
	}

	e.stopUsage()
	db := openReadDB(t, e.dsn)
	var row model.LLMUsageLog
	if err := db.Order("id DESC").First(&row).Error; err != nil {
		t.Fatalf("read usage log: %v", err)
	}
	if row.PromptTokens != 5 || row.CompletionTokens != 0 || row.TotalTokens != 5 {
		t.Fatalf("usage = %+v, want prompt=5 completion=0 total=5", row)
	}
}

func TestEmbeddingsIngressRejectsChatModel(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, `{"object":"list","data":[]}`))
	m := newProviderModel("chat-up", e.upstream.URL+"/v1")
	mustCreateProviderModel(t, e.store, m)
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := postEmbeddings(t, e, token, `{"model":"chat-up","input":"hello"}`)
	assertStatus(t, resp, http.StatusBadRequest)
	out := readBody(t, resp)
	// chat 模型在候选过滤阶段就被排除（嵌入入口只认嵌入协议候选），HTTP 层得到
	// no available upstream model；不会发出上游请求。
	if !strings.Contains(out, "no available upstream model") {
		t.Fatalf("body = %s, want no usable target message", out)
	}
	if e.rec.Calls() != 0 {
		t.Fatalf("upstream calls = %d, want 0", e.rec.Calls())
	}
}

func TestEmbeddingsIngressUpstreamErrorPassthrough(t *testing.T) {
	upstreamErr := `{"error":{"message":"bad input","type":"invalid_request_error","code":"bad","model":"upstream-raw"}}`
	e, token := newEmbeddingIngressEnv(t, respondConstantJSON(http.StatusBadRequest, upstreamErr))

	resp := postEmbeddings(t, e, token, `{"model":"up-embed","input":"hello"}`)
	assertStatus(t, resp, http.StatusBadRequest)
	out := readBody(t, resp)
	if out != upstreamErr {
		t.Fatalf("upstream error body must pass through untouched:\n got %s\nwant %s", out, upstreamErr)
	}
}

func TestEmbeddingsIngressNoUsageStillLogs(t *testing.T) {
	e, token := newEmbeddingIngressEnv(t, respondConstantJSON(http.StatusOK,
		`{"object":"list","data":[{"embedding":[0.1],"index":0}],"model":"up-embed"}`))

	resp := postEmbeddings(t, e, token, `{"model":"up-embed","input":"hello world"}`)
	assertStatus(t, resp, http.StatusOK)

	e.stopUsage()
	db := openReadDB(t, e.dsn)
	var row model.LLMUsageLog
	if err := db.Order("id DESC").First(&row).Error; err != nil {
		t.Fatalf("read usage log: %v", err)
	}
	if row.PromptTokens <= 0 || row.TotalTokens != row.PromptTokens {
		t.Fatalf("usage = %+v, want prompt>0 and total=prompt", row)
	}
}
