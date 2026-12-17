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

package provider_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"aigate/internal/provider"
)

func TestOpenAIProviderEmbeddingPostsToEmbeddings(t *testing.T) {
	allowPrivateForTest(t)

	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"embedding":[0.1],"index":0}],"model":"m","usage":{"prompt_tokens":7,"total_tokens":7}}`))
	}))
	defer srv.Close()

	p := provider.GetProvider("openai-embeddings")
	res, status, err := p.Embedding(context.Background(), "sk-test", srv.URL+"/v1", "m", []byte(`{"input":"hello","model":"m"}`), nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("Embedding = (%v, %d, %v)", res, status, err)
	}
	if gotPath != "/v1/embeddings" || gotAuth != "Bearer sk-test" {
		t.Fatalf("path = %q, auth = %q", gotPath, gotAuth)
	}
	if res.Usage == nil || res.Usage.PromptTokens != 7 || res.Usage.TotalTokens != 7 {
		t.Fatalf("usage = %+v", res.Usage)
	}
}

func TestOpenAIProviderEmbeddingFillsUsageWhenAbsent(t *testing.T) {
	allowPrivateForTest(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[],"model":"m"}`))
	}))
	defer srv.Close()
	p := provider.GetProvider("openai-embeddings")
	res, _, err := p.Embedding(context.Background(), "", srv.URL+"/v1", "m", []byte(`{"input":["hello world"]}`), nil)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Usage == nil || res.Usage.PromptTokens <= 0 || res.Usage.TotalTokens != res.Usage.PromptTokens {
		t.Fatalf("fallback usage = %+v, want prompt>0 and total=prompt", res.Usage)
	}
}

func TestNonEmbeddingProvidersRejectEmbedding(t *testing.T) {
	for _, mt := range []string{"anthropic-messages", "gemini-generate-content", "openai-responses"} {
		_, _, err := provider.GetProvider(mt).Embedding(context.Background(), "k", "http://127.0.0.1:1", "m", []byte(`{}`), nil)
		if !errors.Is(err, provider.ErrEmbeddingNotSupported) {
			t.Errorf("GetProvider(%q).Embedding err = %v, want ErrEmbeddingNotSupported", mt, err)
		}
	}
}
