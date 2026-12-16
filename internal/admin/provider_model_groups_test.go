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
	"testing"
	"time"
)

type modelGroupResp struct {
	Models []modelResp `json:"models"`
}

func mustDecodeInto(t *testing.T, body []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("decode response: %v, body: %s", err, body)
	}
}

func createGroupReq(credIDs []uint) map[string]any {
	return map[string]any{
		"provider": "openai", "model_id": "gpt-group", "model_name": "GPT Group",
		"url": "https://up.example/v1", "model_type": "openai-completions",
		"credential_ids": credIDs, "context_window": 128000,
	}
}

// TestModelGroups_CreateUpdateAndListPrice 覆盖创建 N 行、组更新同步、列表带 current_price。
func TestModelGroups_CreateUpdateAndListPrice(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)
	c1 := createCredential(t, srv, adminToken, "grp-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)
	c2 := createCredential(t, srv, adminToken, "grp-c2", []map[string]any{headerSecret("api_key", "sk-2")}, nil)

	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, createGroupReq([]uint{c1.ID, c2.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	created := mustDecode[modelGroupResp](t, raw)
	if len(created.Models) != 2 || created.Models[0].ID == created.Models[1].ID {
		t.Fatalf("create group models = %+v", created.Models)
	}
	if created.Models[0].CredentialID != c1.ID || created.Models[1].CredentialID != c2.ID {
		t.Fatalf("credential order = %+v", created.Models)
	}
	if created.Models[0].ContextWindow != 128000 {
		t.Fatalf("context window not applied: %+v", created.Models[0])
	}
	repID := created.Models[0].ID

	status, raw = doRequest(t, srv, http.MethodPut, "/admin/provider-model-groups/"+itoa(repID), adminToken, map[string]any{
		"model_name": "Renamed", "context_window": 256000, "currency": "USD",
	})
	assertStatus(t, status, http.StatusOK, raw)
	updated := mustDecode[modelGroupResp](t, raw)
	if len(updated.Models) != 2 {
		t.Fatalf("update group models = %+v", updated.Models)
	}
	for _, m := range updated.Models {
		if m.ModelName != "Renamed" || m.ContextWindow != 256000 || m.Currency != "USD" {
			t.Fatalf("group update incomplete: %+v", m)
		}
	}

	effective := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	priceBody := map[string]any{
		"effective_at": effective, "currency": "USD", "peak_hours": "{}",
		"peak_input_hit_micros": 1, "offpeak_input_hit_micros": 1,
		"offpeak_input_miss_micros": 2, "offpeak_output_micros": 8,
	}
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(repID)+"/prices", adminToken, priceBody)
	assertStatus(t, status, http.StatusCreated, raw)
	priced := mustDecode[modelGroupResp](t, raw)
	if len(priced.Models) != 2 || priced.Models[0].CurrentPrice == nil || priced.Models[1].CurrentPrice == nil {
		t.Fatalf("group price current_price missing: %+v", priced.Models)
	}
	if priced.Models[0].CurrentPrice.Currency != "USD" {
		t.Fatalf("price currency = %+v", priced.Models[0].CurrentPrice)
	}
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(repID)+"/prices", adminToken, priceBody)
	assertStatus(t, status, http.StatusConflict, raw)

	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	list := mustDecode[modelListResp](t, raw)
	for _, m := range list.Models {
		if m.CurrentPrice == nil || m.CurrentPrice.Currency != "USD" {
			t.Fatalf("list current_price = %+v", m)
		}
	}

	pricesResp := struct {
		Prices []struct {
			ID uint `json:"id"`
		} `json:"prices"`
	}{}
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(repID)+"/prices", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	mustDecodeInto(t, raw, &pricesResp)
	if len(pricesResp.Prices) != 1 {
		t.Fatalf("prices = %+v", pricesResp)
	}
	status, raw = doRequest(t, srv, http.MethodDelete,
		"/admin/provider-model-groups/"+itoa(repID)+"/prices/"+itoa(pricesResp.Prices[0].ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(created.Models[1].ID)+"/prices", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[struct {
		Prices []any `json:"prices"`
	}](t, raw); len(got.Prices) != 0 {
		t.Fatalf("variant 2 prices not deleted: %+v", got.Prices)
	}
}

// TestModelGroups_Variants 覆盖添加变体（复制模型级字段与当前价目）、重复 409、未知凭据 400。
func TestModelGroups_Variants(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)
	c1 := createCredential(t, srv, adminToken, "var-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)
	c2 := createCredential(t, srv, adminToken, "var-c2", []map[string]any{headerSecret("api_key", "sk-2")}, nil)

	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, createGroupReq([]uint{c1.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	rep := mustDecode[modelGroupResp](t, raw).Models[0]
	priceBody := map[string]any{
		"effective_at": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), "currency": "USD", "peak_hours": "{}",
	}
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(rep.ID)+"/prices", adminToken, priceBody)
	assertStatus(t, status, http.StatusCreated, raw)

	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(rep.ID)+"/variants", adminToken, map[string]any{
		"credential_id": c2.ID,
	})
	assertStatus(t, status, http.StatusCreated, raw)
	created := mustDecode[struct {
		Model modelResp `json:"model"`
	}](t, raw).Model
	if created.CredentialID != c2.ID || created.CurrentPrice == nil || created.CurrentPrice.Currency != "USD" {
		t.Fatalf("variant response = %+v", created)
	}
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(rep.ID)+"/variants", adminToken, map[string]any{
		"credential_id": c2.ID,
	})
	assertStatus(t, status, http.StatusConflict, raw)
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(rep.ID)+"/variants", adminToken, map[string]any{
		"credential_id": 999999,
	})
	assertStatus(t, status, http.StatusBadRequest, raw)
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(rep.ID)+"/variants", adminToken, map[string]any{})
	assertStatus(t, status, http.StatusBadRequest, raw)
}

// TestModelGroups_DeleteAndValidation 覆盖删除组（引用保护）、credential_ids 校验与 404。
func TestModelGroups_DeleteAndValidation(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)
	c1 := createCredential(t, srv, adminToken, "del-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)
	c2 := createCredential(t, srv, adminToken, "del-c2", []map[string]any{headerSecret("api_key", "sk-2")}, nil)

	bad := []map[string]any{
		{"credential_ids": []uint{}},
		{"credential_ids": []uint{0, c1.ID}},
		{"credential_ids": []uint{999999}},
	}
	for i, patch := range bad {
		body := createGroupReq([]uint{c1.ID})
		for k, v := range patch {
			body[k] = v
		}
		status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, body)
		if status != http.StatusBadRequest {
			t.Fatalf("case %d status = %d body=%s, want 400", i, status, raw)
		}
	}
	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, createGroupReq([]uint{0}))
	assertStatus(t, status, http.StatusCreated, raw)

	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, createGroupReq([]uint{c1.ID, c2.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	group := mustDecode[modelGroupResp](t, raw).Models
	svc := createServiceModel(t, srv, adminToken, "grp-svc", group[0].ID)
	status, raw = doRequest(t, srv, http.MethodDelete, "/admin/provider-model-groups/"+itoa(group[0].ID), adminToken, nil)
	assertStatus(t, status, http.StatusConflict, raw)
	for _, m := range group {
		status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(m.ID), adminToken, nil)
		assertStatus(t, status, http.StatusOK, raw)
	}
	status, raw = doRequest(t, srv, http.MethodDelete, "/admin/service-models/"+itoa(svc.ID), adminToken, nil)
	assertStatus(t, status, http.StatusNoContent, raw)
	status, raw = doRequest(t, srv, http.MethodDelete, "/admin/provider-model-groups/"+itoa(group[0].ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	for _, m := range group {
		status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(m.ID), adminToken, nil)
		assertStatus(t, status, http.StatusNotFound, raw)
	}
	status, raw = doRequest(t, srv, http.MethodPut, "/admin/provider-model-groups/999999", adminToken, map[string]any{"model_name": "x"})
	assertStatus(t, status, http.StatusNotFound, raw)
}
