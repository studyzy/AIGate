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

// 本文件覆盖嵌入模型在管理面的契约：model_type 白名单、billing_mode 默认与跨族变更保护。

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"aigate/internal/model"
)

func TestCreateEmbeddingModelDefaultsInputOnly(t *testing.T) {
	srv, _, token := newAdminServer(t)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models", token, map[string]any{
		"provider": "mock", "model_id": "embed-e", "model_name": "Embed E",
		"url": "https://api.example.com/v1", "model_type": "openai-embeddings",
	})
	assertStatus(t, status, http.StatusCreated, body)
	created := mustDecode[modelResp](t, body)
	if created.ModelType != model.ModelTypeEmbeddings {
		t.Fatalf("model_type = %q, want openai-embeddings", created.ModelType)
	}
	if created.BillingMode != model.BillingModeInputOnly {
		t.Fatalf("billing_mode = %q, want input_only", created.BillingMode)
	}
}

func TestModelTypeFamilyChangeBlockedForEmbedding(t *testing.T) {
	withStrategies(t)
	srv, _, token := newAdminServer(t)

	upstreamID := createModel(t, srv, token, "chat-to-embed", model.ModelTypeOpenAI)
	createServiceModel(t, srv, token, "Manual-Chat-To-Embed", upstreamID)

	status, body := doRequest(t, srv, http.MethodPut, "/admin/provider-models/"+itoa(upstreamID), token,
		map[string]any{"model_type": "openai-embeddings"})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s, want 400 (manual edge blocks chat->embedding family change)", status, body)
	}
	if !strings.Contains(string(body), "detach") {
		t.Fatalf("error should tell the admin to detach the target, got %s", body)
	}
	status, body = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(upstreamID), token, nil)
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[modelResp](t, body); got.ModelType != model.ModelTypeOpenAI {
		t.Fatalf("model_type changed by rejected update: %q", got.ModelType)
	}

	// 无手工边时可改（只是一个未挂手工边的模型）。
	otherID := createModel(t, srv, token, "free-chat", model.ModelTypeOpenAI)
	status, body = doRequest(t, srv, http.MethodPut, "/admin/provider-models/"+itoa(otherID), token,
		map[string]any{"model_type": "openai-embeddings"})
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[modelResp](t, body); got.ModelType != model.ModelTypeEmbeddings {
		t.Fatalf("model_type = %q, want openai-embeddings", got.ModelType)
	}
	_ = context.Background
}

// 模型组路径的跨族保护同样覆盖 chat ↔ 嵌入。
func TestModelGroupUpdateCrossFamilyBlocksEmbedding(t *testing.T) {
	withStrategies(t)
	srv, _, adminToken := newAdminServer(t)
	c1 := createCredential(t, srv, adminToken, "embed-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)

	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken,
		createGroupReqForModel("gpt-embed-family", []uint{c1.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	group := mustDecode[modelGroupResp](t, raw).Models
	createServiceModel(t, srv, adminToken, "embed-family-svc", group[0].ID)

	status, raw = doRequest(t, srv, http.MethodPut, "/admin/provider-model-groups/"+itoa(group[0].ID), adminToken,
		map[string]any{"model_type": "openai-embeddings"})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s, want 400 (manual edge blocks chat->embedding group change)", status, raw)
	}
	if !strings.Contains(string(raw), "detach") {
		t.Fatalf("error should tell the admin to detach the target, got %s", raw)
	}
}

// 导入的嵌入模型默认 billing_mode=input_only（与手工创建一致）。
func TestImportEmbeddingModelDefaultsInputOnly(t *testing.T) {
	srv, store, token := newAdminServer(t)
	payload := map[string]any{
		"dry_run": false,
		"provider_models": []map[string]any{{ // renamed:asserts-absence
			"provider": "acme", "model_id": "m-embed", "model_name": "Embed",
			"url": "http://upstream.example/v1", "model_type": "openai-embeddings",
		}},
	}
	resp, _ := runImport(t, srv, token, payload)
	if resp.Summary.Errors != 0 {
		t.Fatalf("summary = %+v, want no errors", resp.Summary)
	}
	models, err := store.ListProviderModels(context.Background())
	if err != nil || len(models) != 1 {
		t.Fatalf("provider models = %+v, err = %v", models, err)
	}
	if models[0].BillingMode != model.BillingModeInputOnly {
		t.Fatalf("billing_mode = %q, want input_only", models[0].BillingMode)
	}
}
