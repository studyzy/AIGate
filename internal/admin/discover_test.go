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

package admin_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

type discoverResp struct {
	OK        bool             `json:"ok"`
	Models    []string         `json:"models"`
	ModelInfo []map[string]any `json:"model_info"`
	ErrorKind string           `json:"error_kind"`
	Message   string           `json:"message"`
}

// TestDiscoverModels_WithInlineKey 覆盖用请求里的 api_key 向上游拉取模型列表。
func TestDiscoverModels_WithInlineKey(t *testing.T) {
	allowPrivateUpstreamsForTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-inline" {
			t.Errorf("authorization = %q, want Bearer sk-inline", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-a"},{"id":"gpt-b"}]}`))
	}))
	t.Cleanup(upstream.Close)

	srv, _, adminToken := newAdminServer(t)
	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models/discover", adminToken, map[string]any{
		"model_type": "openai-completions",
		"url":        upstream.URL + "/v1",
		"api_key":    "sk-inline",
	})
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[discoverResp](t, body)
	if !got.OK {
		t.Fatalf("ok = false, kind=%q message=%q", got.ErrorKind, got.Message)
	}
	if len(got.Models) != 2 || got.Models[0] != "gpt-a" || got.Models[1] != "gpt-b" {
		t.Fatalf("models = %v, want [gpt-a gpt-b]", got.Models)
	}
}

// TestDiscoverModels_WithCredential 覆盖用已保存凭据的第一个 header 密钥拉取（Anthropic 协议）。
func TestDiscoverModels_WithCredential(t *testing.T) {
	allowPrivateUpstreamsForTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if got := r.Header.Get("x-api-key"); got != "sk-cred" {
			t.Errorf("x-api-key = %q, want sk-cred", got)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-x"}]}`))
	}))
	t.Cleanup(upstream.Close)

	srv, _, adminToken := newAdminServer(t)
	status, body := doRequest(t, srv, http.MethodPost, "/admin/credentials", adminToken, map[string]any{
		"name":    "vendor-a",
		"secrets": []map[string]string{{"key": "api_key", "value": "sk-cred", "location": "header"}},
	})
	assertStatus(t, status, http.StatusCreated, body)
	cred := mustDecode[struct {
		ID uint `json:"id"`
	}](t, body)

	status, body = doRequest(t, srv, http.MethodPost, "/admin/provider-models/discover", adminToken, map[string]any{
		"model_type":    "anthropic-messages",
		"url":           upstream.URL,
		"credential_id": cred.ID,
	})
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[discoverResp](t, body)
	if !got.OK || len(got.Models) != 1 || got.Models[0] != "claude-x" {
		t.Fatalf("unexpected result: %+v", got)
	}
}

// TestDiscoverModels_UpstreamRejectsKey 覆盖上游 401 被归类为 invalid_api_key。
func TestDiscoverModels_UpstreamRejectsKey(t *testing.T) {
	allowPrivateUpstreamsForTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
	}))
	t.Cleanup(upstream.Close)

	srv, _, adminToken := newAdminServer(t)
	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models/discover", adminToken, map[string]any{
		"model_type": "openai-completions",
		"url":        upstream.URL + "/v1",
		"api_key":    "sk-bad",
	})
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[discoverResp](t, body)
	if got.OK || got.ErrorKind != "invalid_api_key" {
		t.Fatalf("ok=%v kind=%q, want ok=false kind=invalid_api_key", got.OK, got.ErrorKind)
	}
}

// TestDiscoverModels_Anonymous 覆盖无凭据（credential_id=0 且无 api_key）匿名拉取模型列表。
func TestDiscoverModels_Anonymous(t *testing.T) {
	allowPrivateUpstreamsForTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("anonymous discover sent Authorization %q", got)
		}
		if got := r.Header.Get("x-api-key"); got != "" {
			t.Errorf("anonymous discover sent x-api-key %q", got)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"local-a"}]}`))
	}))
	t.Cleanup(upstream.Close)

	srv, _, adminToken := newAdminServer(t)
	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models/discover", adminToken, map[string]any{
		"model_type":    "openai-completions",
		"url":           upstream.URL + "/v1",
		"credential_id": 0,
	})
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[discoverResp](t, body)
	if !got.OK || len(got.Models) != 1 || got.Models[0] != "local-a" {
		t.Fatalf("unexpected result: %+v", got)
	}
}

// TestDiscoverModels_BlocksPrivateUpstream 覆盖默认 SSRF 策略下私网上游被拒。
func TestDiscoverModels_BlocksPrivateUpstream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(upstream.Close)

	srv, _, adminToken := newAdminServer(t)
	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models/discover", adminToken, map[string]any{
		"model_type": "openai-completions",
		"url":        upstream.URL + "/v1",
		"api_key":    "sk-x",
	})
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[discoverResp](t, body)
	if got.OK || got.ErrorKind != "network_unreachable" {
		t.Fatalf("ok=%v kind=%q, want ok=false kind=network_unreachable", got.OK, got.ErrorKind)
	}
}

// TestDiscoverModels_ModelInfo 覆盖 DeepSeek 标准形状解析出的能力参数随响应下发。
func TestDiscoverModels_ModelInfo(t *testing.T) {
	allowPrivateUpstreamsForTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[` +
			`{"id":"deepseek-flash","name":"DeepSeek-V4.1-Flash","context_window":1048576,` +
			`"max_output_tokens":393216,"input_modalities":["text","image"],` +
			`"effort":{"supported_levels":["low","high","max"]}},` +
			`{"id":"deepseek-v4-pro"}]}`))
	}))
	t.Cleanup(upstream.Close)

	srv, _, adminToken := newAdminServer(t)
	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models/discover", adminToken, map[string]any{
		"model_type": "openai-completions",
		"url":        upstream.URL + "/v1",
		"api_key":    "sk-inline",
	})
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[discoverResp](t, body)
	if !got.OK || len(got.Models) != 2 || got.Models[0] != "deepseek-flash" || got.Models[1] != "deepseek-v4-pro" {
		t.Fatalf("unexpected result: %+v", got)
	}
	if len(got.ModelInfo) != 2 {
		t.Fatalf("model_info len = %d, want 2: %+v", len(got.ModelInfo), got.ModelInfo)
	}
	// 结构不变量：models 与 model_info 一一对应、顺序一致。
	assertModelInfoAligned(t, got)
	rich := got.ModelInfo[0]
	if rich["id"] != "deepseek-flash" || rich["name"] != "DeepSeek-V4.1-Flash" ||
		rich["context_window"] != float64(1048576) || rich["max_output_tokens"] != float64(393216) ||
		rich["supports_image"] != true {
		t.Fatalf("model_info[0] = %+v", rich)
	}
	levels, ok := rich["effort_levels"].([]any)
	if !ok || len(levels) != 3 || levels[0] != "low" || levels[1] != "high" || levels[2] != "max" {
		t.Fatalf("effort_levels = %v", rich["effort_levels"])
	}
	if len(got.ModelInfo[1]) != 1 || got.ModelInfo[1]["id"] != "deepseek-v4-pro" {
		t.Fatalf("model_info[1] = %+v, want only id", got.ModelInfo[1])
	}
}

// TestDiscoverModels_Mode 覆盖 LiteLLM 形状的 mode 随 model_info 下发：
// chat/embedding/decisions 原样保留，evaluation 归一为 decisions，未知 mode 不出现在响应里。
func TestDiscoverModels_Mode(t *testing.T) {
	allowPrivateUpstreamsForTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[` +
			`{"id":"deepseek-flash","mode":"chat","max_input_tokens":524288},` +
			`{"id":"Qwen3-Embedding-8B","mode":"embedding"},` +
			`{"id":"laya-rl-agent","mode":"decisions"},` +
			`{"id":"eval","mode":"evaluation"},` +
			`{"id":"auto-router"},` +
			`{"id":"weird","mode":"weird"}]}`))
	}))
	t.Cleanup(upstream.Close)

	srv, _, adminToken := newAdminServer(t)
	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models/discover", adminToken, map[string]any{
		"model_type": "openai-completions",
		"url":        upstream.URL + "/v1",
		"api_key":    "sk-inline",
	})
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[discoverResp](t, body)
	if !got.OK || len(got.Models) != 6 {
		t.Fatalf("unexpected result: %+v", got)
	}
	assertModelInfoAligned(t, got)
	want := []any{"chat", "embedding", "decisions", "decisions", nil, nil}
	for i, mode := range want {
		if got.ModelInfo[i]["mode"] != mode {
			t.Fatalf("model_info[%d].mode = %v, want %v", i, got.ModelInfo[i]["mode"], mode)
		}
	}
	for _, i := range []int{4, 5} {
		if _, present := got.ModelInfo[i]["mode"]; present {
			t.Fatalf("model_info[%d] should omit mode, got %+v", i, got.ModelInfo[i])
		}
	}
}

// TestDiscoverModels_ModelInfoOmittedForOldShape 覆盖老形状下 model_info 只带 id。
func TestDiscoverModels_ModelInfoOmittedForOldShape(t *testing.T) {
	allowPrivateUpstreamsForTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-a"}]}`))
	}))
	t.Cleanup(upstream.Close)

	srv, _, adminToken := newAdminServer(t)
	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models/discover", adminToken, map[string]any{
		"model_type": "openai-completions",
		"url":        upstream.URL + "/v1",
		"api_key":    "sk-inline",
	})
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[discoverResp](t, body)
	if !got.OK || len(got.Models) != 1 || got.Models[0] != "gpt-a" {
		t.Fatalf("unexpected result: %+v", got)
	}
	if len(got.ModelInfo) != 1 || len(got.ModelInfo[0]) != 1 || got.ModelInfo[0]["id"] != "gpt-a" {
		t.Fatalf("model_info = %+v, want only id", got.ModelInfo)
	}
	assertModelInfoAligned(t, got)
}

// TestDiscoverModels_BlankIDRowKeepsAlignment 覆盖空 id 行被跳过时两个数组仍然逐项对齐。
func TestDiscoverModels_BlankIDRowKeepsAlignment(t *testing.T) {
	allowPrivateUpstreamsForTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":""},{"id":"ok"},{"id":"  "},{"name":"no-id"}]}`))
	}))
	t.Cleanup(upstream.Close)

	srv, _, adminToken := newAdminServer(t)
	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models/discover", adminToken, map[string]any{
		"model_type": "openai-completions",
		"url":        upstream.URL + "/v1",
		"api_key":    "sk-inline",
	})
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[discoverResp](t, body)
	if !got.OK || len(got.Models) != 1 || got.Models[0] != "ok" {
		t.Fatalf("models = %v, want [ok]", got.Models)
	}
	assertModelInfoAligned(t, got)
}

// assertModelInfoAligned 断言 models[i] 与 model_info[i].id 逐项相等。
func assertModelInfoAligned(t *testing.T, got discoverResp) {
	t.Helper()
	if len(got.Models) != len(got.ModelInfo) {
		t.Fatalf("len(models)=%d, len(model_info)=%d, want equal", len(got.Models), len(got.ModelInfo))
	}
	for i := range got.Models {
		if got.ModelInfo[i]["id"] != got.Models[i] {
			t.Fatalf("model_info[%d].id = %v, want %q", i, got.ModelInfo[i]["id"], got.Models[i])
		}
	}
}

// TestDiscoverModels_EmptyUpstream 覆盖上游返回空列表时成功响应仍带 models 与 model_info 空数组。
func TestDiscoverModels_EmptyUpstream(t *testing.T) {
	allowPrivateUpstreamsForTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(upstream.Close)

	srv, _, adminToken := newAdminServer(t)
	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models/discover", adminToken, map[string]any{
		"model_type": "openai-completions",
		"url":        upstream.URL + "/v1",
		"api_key":    "sk-inline",
	})
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[discoverResp](t, body)
	if !got.OK || len(got.Models) != 0 || got.ModelInfo == nil || len(got.ModelInfo) != 0 {
		t.Fatalf("unexpected result: %+v (model_info nil=%v)", got, got.ModelInfo == nil)
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("decode raw body: %v", err)
	}
	for _, key := range []string{"models", "model_info"} {
		if _, present := raw[key]; !present {
			t.Fatalf("%s should be present as an empty array on success: %s", key, body)
		}
	}
}
