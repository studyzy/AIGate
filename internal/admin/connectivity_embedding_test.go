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

// 本文件钉住嵌入模型（openai-embeddings）的连通性探测走 /embeddings。

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestModelConnectivity_EmbeddingUpstream(t *testing.T) {
	allowPrivateUpstreamsForTest(t)
	srv, _, adminToken := newAdminServer(t)

	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"embedding":[0.1,0.2],"index":0}],"model":"embed-1"}`))
	}))
	defer upstream.Close()

	id := createProbeModel(t, srv, adminToken, "m-embed", "openai-embeddings", upstream.URL+"/v1")
	status, resp := probeModel(t, srv, adminToken, id)
	if status != http.StatusOK || !resp.OK {
		t.Fatalf("status = %d, ok = %v, message = %q", status, resp.OK, resp.Message)
	}
	if gotPath != "/v1/embeddings" {
		t.Fatalf("upstream path = %q, want /v1/embeddings", gotPath)
	}
}
