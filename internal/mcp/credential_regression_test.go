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

package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"aigate/internal/model"
	"aigate/internal/provider"
)

// TestMCPUpstreamAuthStillInjectsNamedHeaders 是删模型侧密钥后的合入功能回归：
// credentials 表保持多密钥项，GetSecrets() 仍返回任意 SecretItem.Key，
// authTransport 仍按这些头名逐项注入上游请求（非 header 位置不注入）。
func TestMCPUpstreamAuthStillInjectsNamedHeaders(t *testing.T) {
	allowLoopbackUpstreams(t)
	store := newUpstreamTestStore(t)
	credID := mustCreateUpstreamCredential(t, store, true,
		model.SecretItem{Key: "X-Api-Key", Value: "secret-a", Location: model.SecretLocationHeader},
		model.SecretItem{Key: "X-Tenant-Token", Value: "secret-b", Location: model.SecretLocationHeader},
		model.SecretItem{Key: "X-Query", Value: "ignored", Location: "query"},
	)

	cred, err := store.GetCredentialByID(context.Background(), credID)
	if err != nil {
		t.Fatalf("GetCredentialByID: %v", err)
	}
	items, err := cred.GetSecrets()
	if err != nil {
		t.Fatalf("GetSecrets: %v", err)
	}
	if len(items) != 3 || items[0].Key != "X-Api-Key" || items[1].Key != "X-Tenant-Token" {
		t.Fatalf("GetSecrets = %+v, want three items with arbitrary header names", items)
	}

	var got http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	srv := &Server{
		ID: 1, Transport: "http", URL: up.URL,
		AuthMode: "credential", CredentialID: credID,
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, up.URL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	tr := &authTransport{base: provider.SSRFSafeHTTPClient().Transport, srv: srv, store: store}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	_ = resp.Body.Close()
	for key, want := range map[string]string{
		"X-Api-Key":      "secret-a",
		"X-Tenant-Token": "secret-b",
	} {
		if v := got.Get(key); v != want {
			t.Errorf("upstream %s = %q, want %q", key, v, want)
		}
	}
	if v := got.Get("X-Query"); v != "" {
		t.Errorf("non-header secret leaked as X-Query = %q", v)
	}
}
