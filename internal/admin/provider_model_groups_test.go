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
	"strings"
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
	return createGroupReqForModel("gpt-group", credIDs)
}

func createGroupReqForModel(modelID string, credIDs []uint) map[string]any {
	return map[string]any{
		"provider": "openai", "model_id": modelID, "model_name": "GPT Group",
		"url": "https://up.example/v1", "model_type": "openai-completions",
		"credential_ids": credIDs, "context_window": 128000,
	}
}

type modelGroupLimitResp struct {
	Models []struct {
		RPMLimit int `json:"rpm_limit"`
		TPMLimit int `json:"tpm_limit"`
	} `json:"models"`
}

// TestModelGroups_RateLimitSync 覆盖组内限流字段的创建回显、整组同步清零与负值校验。
func TestModelGroups_RateLimitSync(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)
	c1 := createCredential(t, srv, adminToken, "rl-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)
	c2 := createCredential(t, srv, adminToken, "rl-c2", []map[string]any{headerSecret("api_key", "sk-2")}, nil)
	req := createGroupReq([]uint{c1.ID, c2.ID})
	req["rpm_limit"] = 5
	req["tpm_limit"] = 500

	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, req)
	assertStatus(t, status, http.StatusCreated, raw)
	created := mustDecode[modelGroupLimitResp](t, raw)
	if len(created.Models) != 2 {
		t.Fatalf("create group models = %+v", created.Models)
	}
	for _, m := range created.Models {
		if m.RPMLimit != 5 || m.TPMLimit != 500 {
			t.Fatalf("create echo = (%d, %d), want (5, 500)", m.RPMLimit, m.TPMLimit)
		}
	}
	repID := mustDecode[modelGroupResp](t, raw).Models[0].ID

	path := "/admin/provider-model-groups/" + itoa(repID)
	status, raw = doRequest(t, srv, http.MethodPut, path, adminToken, map[string]any{
		"rpm_limit": 0, "tpm_limit": 99,
	})
	assertStatus(t, status, http.StatusOK, raw)
	for _, m := range mustDecode[modelGroupLimitResp](t, raw).Models {
		if m.RPMLimit != 0 || m.TPMLimit != 99 {
			t.Fatalf("group update echo = (%d, %d), want (0, 99)", m.RPMLimit, m.TPMLimit)
		}
	}
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	list := mustDecode[struct {
		Models []struct {
			RPMLimit int `json:"rpm_limit"`
			TPMLimit int `json:"tpm_limit"`
		} `json:"models"`
	}](t, raw)
	for _, m := range list.Models {
		if m.RPMLimit != 0 || m.TPMLimit != 99 {
			t.Fatalf("after group update = (%d, %d), want (0, 99)", m.RPMLimit, m.TPMLimit)
		}
	}

	status, raw = doRequest(t, srv, http.MethodPut, path, adminToken, map[string]any{"rpm_limit": -1})
	assertStatus(t, status, http.StatusBadRequest, raw)
	if msg := decodeError(t, raw).Error.Message; !strings.Contains(msg, "rpm_limit") {
		t.Errorf("error = %q, want containing rpm_limit", msg)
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

	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	unpriced := mustDecode[modelListResp](t, raw)
	if len(unpriced.Models) != 2 {
		t.Fatalf("unpriced model list = %+v", unpriced.Models)
	}
	for _, m := range unpriced.Models {
		if m.CurrentPrice != nil {
			t.Fatalf("model %d should have nil current_price before pricing: %+v", m.ID, m.CurrentPrice)
		}
	}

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
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	for _, m := range mustDecode[modelListResp](t, raw).Models {
		if m.CurrentPrice != nil {
			t.Fatalf("model %d current_price should be nil after price delete: %+v", m.ID, m.CurrentPrice)
		}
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
	if created.URL != rep.URL || !created.Enabled {
		t.Fatalf("variant should inherit rep url and default enabled: variant=%+v rep.url=%q", created, rep.URL)
	}
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(rep.ID)+"/variants", adminToken, map[string]any{
		"credential_id": c2.ID,
	})
	assertStatus(t, status, http.StatusConflict, raw)
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(rep.ID)+"/variants", adminToken, map[string]any{
		"credential_id": 0, "enabled": false,
	})
	assertStatus(t, status, http.StatusCreated, raw)
	disabled := mustDecode[struct {
		Model modelResp `json:"model"`
	}](t, raw).Model
	if disabled.CredentialID != 0 || disabled.Enabled || disabled.URL != rep.URL {
		t.Fatalf("disabled credential_id=0 variant = %+v, rep.url=%q", disabled, rep.URL)
	}
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(disabled.ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[modelResp](t, raw); got.CredentialID != 0 || got.Enabled || got.URL != rep.URL {
		t.Fatalf("disabled variant not persisted: %+v", got)
	}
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
	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, createGroupReqForModel("gpt-zero", []uint{0}))
	assertStatus(t, status, http.StatusCreated, raw)
	zeroGroup := mustDecode[modelGroupResp](t, raw).Models[0]

	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, createGroupReq([]uint{c1.ID, c2.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	group := mustDecode[modelGroupResp](t, raw).Models
	// 目标是组内非代表行，删除整组仍应被拒绝且一行都不删。
	svc := createServiceModel(t, srv, adminToken, "grp-svc", group[1].ID)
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
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(zeroGroup.ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	status, raw = doRequest(t, srv, http.MethodPut, "/admin/provider-model-groups/999999", adminToken, map[string]any{"model_name": "x"})
	assertStatus(t, status, http.StatusNotFound, raw)
}

// TestModelGroups_CreateRejectsDuplicateGroup 覆盖 POST 仅创建新组：同 (provider, model_id) 已存在返回 409。
func TestModelGroups_CreateRejectsDuplicateGroup(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)
	c1 := createCredential(t, srv, adminToken, "dup-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)
	c2 := createCredential(t, srv, adminToken, "dup-c2", []map[string]any{headerSecret("api_key", "sk-2")}, nil)

	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, createGroupReqForModel("gpt-dup", []uint{c1.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, createGroupReqForModel("gpt-dup", []uint{c2.ID}))
	assertStatus(t, status, http.StatusConflict, raw)
	if !strings.Contains(string(raw), "a provider model group with this provider and model_id already exists") {
		t.Fatalf("duplicate group message = %s", raw)
	}
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[modelListResp](t, raw); len(got.Models) != 1 {
		t.Fatalf("duplicate create should not add rows: %+v", got.Models)
	}
}

// TestModelGroups_UpdateCrossFamilyChecksAllRows 覆盖跨族更新检查组内每一行（含非代表行），且参数校验优先。
func TestModelGroups_UpdateCrossFamilyChecksAllRows(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)
	c1 := createCredential(t, srv, adminToken, "cross-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)
	c2 := createCredential(t, srv, adminToken, "cross-c2", []map[string]any{headerSecret("api_key", "sk-2")}, nil)
	body := createGroupReqForModel("gpt-cross", []uint{c1.ID, c2.ID})
	body["model_type"] = "openai-decisions"
	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, body)
	assertStatus(t, status, http.StatusCreated, raw)
	group := mustDecode[modelGroupResp](t, raw).Models
	createServiceModel(t, srv, adminToken, "cross-svc", group[1].ID)

	// 非法 model_type 必须先返回纯字段校验错误，而不是跨族 target 错误。
	status, raw = doRequest(t, srv, http.MethodPut, "/admin/provider-model-groups/"+itoa(group[0].ID), adminToken, map[string]any{
		"model_type": "not-a-model-type",
	})
	assertStatus(t, status, http.StatusBadRequest, raw)
	if !strings.Contains(string(raw), "model_type must be one of") {
		t.Fatalf("invalid model_type should fail validation first: %s", raw)
	}

	status, raw = doRequest(t, srv, http.MethodPut, "/admin/provider-model-groups/"+itoa(group[0].ID), adminToken, map[string]any{
		"model_type": "openai-completions",
	})
	assertStatus(t, status, http.StatusBadRequest, raw)
	if !strings.Contains(string(raw), "target") {
		t.Fatalf("cross-family update of targeted group should mention targets: %s", raw)
	}
	for _, m := range group {
		status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(m.ID), adminToken, nil)
		assertStatus(t, status, http.StatusOK, raw)
		if got := mustDecode[modelResp](t, raw); got.ModelType != "openai-decisions" {
			t.Fatalf("model %d model_type changed after rejected update: %+v", m.ID, got)
		}
	}
}

// TestModelGroups_UpdateDoesNotChangeOtherGroup 覆盖组更新只影响当前 (provider, model_id) 组。
func TestModelGroups_UpdateDoesNotChangeOtherGroup(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)
	c1 := createCredential(t, srv, adminToken, "iso-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)
	c2 := createCredential(t, srv, adminToken, "iso-c2", []map[string]any{headerSecret("api_key", "sk-2")}, nil)

	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, createGroupReqForModel("gpt-a", []uint{c1.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	groupA := mustDecode[modelGroupResp](t, raw).Models[0]
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, createGroupReqForModel("gpt-b", []uint{c2.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	groupB := mustDecode[modelGroupResp](t, raw).Models[0]

	status, raw = doRequest(t, srv, http.MethodPut, "/admin/provider-model-groups/"+itoa(groupA.ID), adminToken, map[string]any{
		"model_name": "Renamed A", "context_window": 256000,
	})
	assertStatus(t, status, http.StatusOK, raw)

	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(groupB.ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	gotB := mustDecode[modelResp](t, raw)
	if gotB.ModelName != groupB.ModelName || gotB.ContextWindow != groupB.ContextWindow {
		t.Fatalf("update on group a changed group b: got %+v, before %+v", gotB, groupB)
	}
}

// TestModelGroups_PriceConflictRollsBackGroup 覆盖组价目在后续变体冲突时整组事务回滚。
func TestModelGroups_PriceConflictRollsBackGroup(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)
	c1 := createCredential(t, srv, adminToken, "rb-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)
	c2 := createCredential(t, srv, adminToken, "rb-c2", []map[string]any{headerSecret("api_key", "sk-2")}, nil)
	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, createGroupReqForModel("gpt-rollback", []uint{c1.ID, c2.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	group := mustDecode[modelGroupResp](t, raw).Models

	priceBody := map[string]any{
		"effective_at": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
		"currency":     "USD", "peak_hours": "{}",
	}
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-models/"+itoa(group[1].ID)+"/prices", adminToken, priceBody)
	assertStatus(t, status, http.StatusCreated, raw)
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(group[0].ID)+"/prices", adminToken, priceBody)
	assertStatus(t, status, http.StatusConflict, raw)

	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(group[0].ID)+"/prices", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[struct {
		Prices []any `json:"prices"`
	}](t, raw); len(got.Prices) != 0 {
		t.Fatalf("representative prices should be rolled back: %+v", got.Prices)
	}
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(group[1].ID)+"/prices", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[struct {
		Prices []any `json:"prices"`
	}](t, raw); len(got.Prices) != 1 {
		t.Fatalf("pre-existing variant price should survive rollback: %+v", got.Prices)
	}
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(group[0].ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[modelResp](t, raw); got.CurrentPrice != nil {
		t.Fatalf("representative current_price should be nil after rollback: %+v", got.CurrentPrice)
	}
}

// TestModelGroups_CurrentPriceIgnoresFutureSnapshot 覆盖列表与组价目响应都不把
// 尚未生效的未来价目当成 current_price。
func TestModelGroups_CurrentPriceIgnoresFutureSnapshot(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)
	c1 := createCredential(t, srv, adminToken, "fut-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)
	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, createGroupReqForModel("gpt-future-price", []uint{c1.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	repID := mustDecode[modelGroupResp](t, raw).Models[0].ID

	now := time.Now().UTC()
	pastEffective := now.Add(-time.Hour).Format(time.RFC3339)
	futureEffective := now.Add(time.Hour).Format(time.RFC3339)
	pastBody := map[string]any{
		"effective_at": pastEffective, "currency": "USD", "peak_hours": "{}",
		"offpeak_output_micros": 111,
	}
	futureBody := map[string]any{
		"effective_at": futureEffective, "currency": "USD", "peak_hours": "{}",
		"offpeak_output_micros": 222,
	}
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(repID)+"/prices", adminToken, pastBody)
	assertStatus(t, status, http.StatusCreated, raw)
	if got := mustDecode[modelGroupResp](t, raw); len(got.Models) != 1 || got.Models[0].CurrentPrice == nil ||
		got.Models[0].CurrentPrice.EffectiveAt != pastEffective {
		t.Fatalf("group current_price after past price = %+v", got.Models)
	}

	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(repID)+"/prices", adminToken, futureBody)
	assertStatus(t, status, http.StatusCreated, raw)
	if got := mustDecode[modelGroupResp](t, raw); len(got.Models) != 1 || got.Models[0].CurrentPrice == nil ||
		got.Models[0].CurrentPrice.EffectiveAt != pastEffective {
		t.Fatalf("group current_price after future price = %+v, want past snapshot (%s)", got.Models, pastEffective)
	}

	status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	list := mustDecode[modelListResp](t, raw)
	for _, m := range list.Models {
		if m.ID != repID {
			continue
		}
		if m.CurrentPrice == nil || m.CurrentPrice.EffectiveAt != pastEffective {
			t.Fatalf("list current_price = %+v, want past snapshot (%s)", m.CurrentPrice, pastEffective)
		}
	}
}
