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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestOpenAIProviderEmbeddingPreservesLargeNumbers(t *testing.T) {
	allowPrivateForTest(t)
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := new(strings.Builder)
		_, _ = io.Copy(buf, r.Body)
		gotBody = buf.String()
		_, _ = w.Write([]byte(`{"object":"list","data":[],"model":"m"}`))
	}))
	defer srv.Close()
	p := provider.GetProvider("openai-embeddings")
	reqBody := []byte(`{"input":"hello","seed":9007199254740993,"big":12345678901234567890}`)
	if _, _, err := p.Embedding(context.Background(), "", srv.URL+"/v1", "up-m", reqBody, nil); err != nil {
		t.Fatalf("Embedding err = %v", err)
	}
	if !strings.Contains(gotBody, `"seed":9007199254740993`) || !strings.Contains(gotBody, `"big":12345678901234567890`) {
		t.Fatalf("request body lost integer precision: %s", gotBody)
	}
}

func TestOpenAIProviderEmbeddingRejectsNonObjectBody(t *testing.T) {
	p := provider.GetProvider("openai-embeddings")
	_, _, err := p.Embedding(context.Background(), "", "http://127.0.0.1:1/v1", "m", []byte(`[1,2,3]`), nil)
	if !errors.Is(err, provider.ErrInvalidEmbeddingBody) {
		t.Fatalf("err = %v, want ErrInvalidEmbeddingBody", err)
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
