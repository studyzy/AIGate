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

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aigate/internal/model"
)

func TestRejectNonEmbeddingModel(t *testing.T) {
	h := &Handler{}
	rec := httptest.NewRecorder()
	if h.rejectNonEmbeddingModel(rec, model.ModelTypeOpenAI) {
		t.Fatal("openai-completions must be rejected by embedding ingress")
	}
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "does not support embeddings") {
		t.Fatalf("guard response = %d %s", rec.Code, rec.Body.String())
	}
	rec2 := httptest.NewRecorder()
	if !h.rejectNonEmbeddingModel(rec2, model.ModelTypeEmbeddings) {
		t.Fatalf("embedding model must pass guard, got %d %s", rec2.Code, rec2.Body.String())
	}
}
