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
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// TestModelConnectivity_UsesCredentialSecret 覆盖模型引用凭据时的连通性探测：
// 探测必须使用凭据中的 header 密钥（凭据优先），而非模型自身 api_key。
func TestModelConnectivity_UsesCredentialSecret(t *testing.T) {
	allowPrivateUpstreamsForTest(t)
	srv, _, _, adminToken := credServer(t)

	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
	}))
	defer upstream.Close()

	cred := createCredential(t, srv, adminToken, "probe-cred", []map[string]any{
		headerSecret("Authorization", "sk-cred-probe"),
	}, nil)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models", adminToken, map[string]any{
		"provider":      "mock",
		"model_id":      "m-cred-probe",
		"model_name":    "m-cred-probe",
		"url":           upstream.URL + "/v1",
		"api_key":       upstreamPlainKey,
		"credential_id": cred.ID,
		"model_type":    "openai-completions",
	})
	assertStatus(t, status, http.StatusCreated, body)
	modelID := mustDecode[modelCredResp](t, body).ID

	status, resp := probeModel(t, srv, adminToken, modelID)
	if status != http.StatusOK || !resp.OK {
		t.Fatalf("probe want ok, got status=%d resp=%+v", status, resp)
	}
	if gotAuth != "Bearer sk-cred-probe" {
		t.Fatalf(
			"upstream Authorization = %q, want credential secret Bearer sk-cred-probe (not model api_key)",
			gotAuth,
		)
	}
}

// TestModelConnectivity_DisabledCredentialFailsWithoutFallback 覆盖凭据不可用时探测直接失败：
// 不再回退模型自身 api_key，也不向上游发出请求。
func TestModelConnectivity_DisabledCredentialFailsWithoutFallback(t *testing.T) {
	allowPrivateUpstreamsForTest(t)
	srv, _, _, adminToken := credServer(t)

	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
	}))
	defer upstream.Close()

	cred := createCredential(t, srv, adminToken, "probe-disabled-cred", []map[string]any{
		headerSecret("Authorization", "sk-cred-probe"),
	}, nil)
	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models", adminToken, map[string]any{
		"provider":      "mock",
		"model_id":      "m-disabled-cred",
		"model_name":    "m-disabled-cred",
		"url":           upstream.URL + "/v1",
		"api_key":       upstreamPlainKey,
		"credential_id": cred.ID,
		"model_type":    "openai-completions",
	})
	assertStatus(t, status, http.StatusCreated, body)
	modelID := mustDecode[modelCredResp](t, body).ID

	status, raw := doRequest(t, srv, http.MethodPut, "/admin/credentials/"+itoa(cred.ID), adminToken,
		map[string]any{"enabled": false})
	assertStatus(t, status, http.StatusOK, raw)

	status, _ = probeModel(t, srv, adminToken, modelID)
	if status != http.StatusInternalServerError {
		t.Fatalf("probe status = %d, want 500 (credential unavailable)", status)
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream hits = %d, want 0 (no fallback to model api_key)", hits.Load())
	}
}
