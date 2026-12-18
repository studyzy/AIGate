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
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"aigate/internal/model"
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
		"base": map[string]any{
			"input_nanos": "1", "output_nanos": "8", "cache_read_nanos": "0", "cache_write_nanos": "0",
		},
		"rates": []map[string]any{
			{"component": "output", "period": "peak", "context_min_tokens": 128000, "amount_nanos": "20"},
		},
	}
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(repID)+"/prices", adminToken, priceBody)
	assertStatus(t, status, http.StatusCreated, raw)
	priced := mustDecode[modelGroupResp](t, raw)
	if len(priced.Models) != 2 || priced.Models[0].CurrentPrice == nil || priced.Models[1].CurrentPrice == nil {
		t.Fatalf("group price current_price missing: %+v", priced.Models)
	}
	if priced.Models[0].CurrentPrice.Currency != "USD" ||
		priced.Models[0].CurrentPrice.Base.OutputNanos != 8 ||
		len(priced.Models[0].CurrentPrice.Rates) != 1 || priced.Models[0].CurrentPrice.Rates[0].AmountNanos != 20 {
		t.Fatalf("price response = %+v", priced.Models[0].CurrentPrice)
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
		"base": map[string]any{
			"input_nanos": "1", "output_nanos": "8", "cache_read_nanos": "0", "cache_write_nanos": "0",
		},
		"rates": []map[string]any{},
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

// TestModelGroups_CreateAutoCreatesServiceModelAndDeleteCleansAutoTargets 覆盖模型组创建自动生成路由实例与
// 自动候选边（routing_strategy=simple-shuffle、target auto_created=true），删除模型组后自动边被清理且请求成功。
func TestModelGroups_CreateAutoCreatesServiceModelAndDeleteCleansAutoTargets(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)
	c1 := createCredential(t, srv, adminToken, "auto-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)

	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken,
		createGroupReqForModel("gpt-auto", []uint{c1.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	group := mustDecode[modelGroupResp](t, raw).Models

	status, raw = doRequest(t, srv, http.MethodGet, "/admin/service-models", adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	list := mustDecode[serviceModelListResp](t, raw)
	var svc *serviceModelResp
	for i := range list.ServiceModels {
		if list.ServiceModels[i].Name == "openai/gpt-auto" {
			svc = &list.ServiceModels[i]
		}
	}
	if svc == nil {
		t.Fatalf("auto service model openai/gpt-auto not created: %+v", list.ServiceModels)
	}
	if svc.RoutingStrategy != "simple-shuffle" {
		t.Fatalf("routing_strategy = %q, want simple-shuffle", svc.RoutingStrategy)
	}

	targetsPath := "/admin/service-models/" + itoa(svc.ID) + "/targets"
	status, raw = doRequest(t, srv, http.MethodGet, targetsPath, adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	targets := mustDecode[serviceModelTargetsResp](t, raw).Targets
	if len(targets) != 1 || !targets[0].AutoCreated {
		t.Fatalf("auto targets = %+v, want one auto_created=true", targets)
	}

	status, raw = doRequest(t, srv, http.MethodDelete, "/admin/provider-model-groups/"+itoa(group[0].ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	status, raw = doRequest(t, srv, http.MethodGet, targetsPath, adminToken, nil)
	assertStatus(t, status, http.StatusNotFound, raw)
}

// 模型组的自动候选边不阻塞整组跨族改 model_type；任一行的手工候选边仍阻塞整组变更。
func TestModelGroups_CrossFamilyAllowedWhenOnlyAutoEdgesExist(t *testing.T) {
	withStrategies(t)
	srv, _, adminToken := newAdminServer(t)
	c1 := createCredential(t, srv, adminToken, "family-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)

	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken,
		createGroupReqForModel("gpt-auto-family", []uint{c1.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	group := mustDecode[modelGroupResp](t, raw).Models
	groupPath := "/admin/provider-model-groups/" + itoa(group[0].ID)

	// 只有自动边：整组改到决策族放行。
	status, raw = doRequest(t, srv, http.MethodPut, groupPath, adminToken,
		map[string]any{"model_type": "systemone"})
	assertStatus(t, status, http.StatusOK, raw)
	for _, m := range mustDecode[modelGroupResp](t, raw).Models {
		if m.ModelType != model.ModelTypeSystemOne {
			t.Fatalf("model_type = %q, want systemone", m.ModelType)
		}
	}

	// 给其中一行加手工候选边后，整组改回 chat 族被拒绝。
	manualSvc := createServiceModel(t, srv, adminToken, "Manual-Group-Family", group[0].ID)
	status, raw = doRequest(t, srv, http.MethodPut, groupPath, adminToken,
		map[string]any{"model_type": "openai-completions"})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s, want 400 (manual edge blocks family change)", status, raw)
	}
	if !strings.Contains(string(raw), "detach") {
		t.Fatalf("error should tell the admin to detach the target, got %s", raw)
	}

	// 删除手工服务模型（级联清理手工边）后放行。
	status, raw = doRequest(t, srv, http.MethodDelete, "/admin/service-models/"+itoa(manualSvc.ID), adminToken, nil)
	assertStatus(t, status, http.StatusNoContent, raw)
	status, raw = doRequest(t, srv, http.MethodPut, groupPath, adminToken,
		map[string]any{"model_type": "openai-completions"})
	assertStatus(t, status, http.StatusOK, raw)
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
		"base": map[string]any{
			"input_nanos": "1", "output_nanos": "8", "cache_read_nanos": "0", "cache_write_nanos": "0",
		},
		"rates": []map[string]any{},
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
		"base": map[string]any{
			"input_nanos": "0", "output_nanos": "111", "cache_read_nanos": "0", "cache_write_nanos": "0",
		},
		"rates": []map[string]any{},
	}
	futureBody := map[string]any{
		"effective_at": futureEffective, "currency": "USD", "peak_hours": "{}",
		"base": map[string]any{
			"input_nanos": "0", "output_nanos": "222", "cache_read_nanos": "0", "cache_write_nanos": "0",
		},
		"rates": []map[string]any{},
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

// TestModelGroups_PriceRatesDeleteAndInUse 覆盖组价目新契约（base+rates）、跨变体建删、
// 被用量引用时删除 409、非组内 price_id 404 与删除模型组清理费率行。
func TestModelGroups_PriceRatesDeleteAndInUse(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()
	c1 := createCredential(t, srv, adminToken, "pr-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)
	c2 := createCredential(t, srv, adminToken, "pr-c2", []map[string]any{headerSecret("api_key", "sk-2")}, nil)

	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken,
		createGroupReqForModel("gpt-price-rates", []uint{c1.ID, c2.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	group := mustDecode[modelGroupResp](t, raw).Models
	repID := group[0].ID
	groupPath := "/admin/provider-model-groups/" + itoa(repID)

	validBase := func() map[string]any {
		return map[string]any{
			"input_nanos": "1", "output_nanos": "8", "cache_read_nanos": "2", "cache_write_nanos": "3",
		}
	}
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"missing base", map[string]any{"effective_at": time.Now().UTC().Format(time.RFC3339), "rates": []map[string]any{}}},
		{"partial base", map[string]any{
			"effective_at": time.Now().UTC().Format(time.RFC3339),
			"base":         map[string]any{"input_nanos": "1"},
		}},
		{"rate missing amount_nanos", map[string]any{
			"effective_at": time.Now().UTC().Format(time.RFC3339),
			"base":         validBase(),
			"rates":        []map[string]any{{"component": "output", "period": "", "context_min_tokens": 0}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := doRequest(t, srv, http.MethodPost, groupPath+"/prices", adminToken, tc.body)
			assertStatus(t, status, http.StatusBadRequest, raw)
		})
	}

	// 建一份未被引用的价目：组内每个变体各有一条头与两条费率。
	effective1 := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	body1 := map[string]any{
		"effective_at": effective1, "currency": "CNY", "peak_hours": "{}",
		"base": validBase(),
		"rates": []map[string]any{
			{"component": "output", "period": "peak", "context_min_tokens": 128000, "amount_nanos": "20"},
			{"component": "input", "period": "offpeak", "context_min_tokens": 0, "amount_nanos": "3"},
		},
	}
	status, raw = doRequest(t, srv, http.MethodPost, groupPath+"/prices", adminToken, body1)
	assertStatus(t, status, http.StatusCreated, raw)
	priced := mustDecode[struct {
		Models []modelResp `json:"models"`
	}](t, raw).Models
	if len(priced) != 2 {
		t.Fatalf("group price models = %+v", priced)
	}
	priceIDs1 := make([]uint, len(priced))
	for i, m := range priced {
		if m.CurrentPrice == nil || m.CurrentPrice.Base.OutputNanos != 8 || len(m.CurrentPrice.Rates) != 2 {
			t.Fatalf("variant %d current_price = %+v", i, m.CurrentPrice)
		}
		priceIDs1[i] = m.CurrentPrice.ID
	}
	if priceIDs1[0] == priceIDs1[1] {
		t.Fatalf("group variants share price id: %v", priceIDs1)
	}
	for _, pid := range priceIDs1 {
		if rates, err := store.ListAIModelPriceRates(ctx, pid); err != nil || len(rates) != 2 {
			t.Fatalf("price %d rates = %+v err=%v, want 2", pid, rates, err)
		}
	}

	// 用任一变体的 price_id 删除都应删掉全组同一生效时刻的头与费率。
	status, raw = doRequest(t, srv, http.MethodDelete, groupPath+"/prices/"+itoa(priceIDs1[0]), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	for _, m := range group {
		status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(m.ID)+"/prices", adminToken, nil)
		assertStatus(t, status, http.StatusOK, raw)
		if got := mustDecode[priceListResp](t, raw); len(got.Prices) != 0 {
			t.Fatalf("variant %d prices after group delete = %+v", m.ID, got.Prices)
		}
	}
	for _, pid := range priceIDs1 {
		if rates, err := store.ListAIModelPriceRates(ctx, pid); err != nil || len(rates) != 0 {
			t.Fatalf("price %d rates after group delete = %+v err=%v", pid, rates, err)
		}
	}

	// 再建一份价目并让其中一个变体被用量引用：整组删除应 409 且保留全部快照与费率。
	effective2 := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	body2 := map[string]any{
		"effective_at": effective2, "currency": "CNY", "peak_hours": "{}",
		"base": validBase(),
		"rates": []map[string]any{
			{"component": "output", "period": "", "context_min_tokens": 0, "amount_nanos": "9"},
		},
	}
	status, raw = doRequest(t, srv, http.MethodPost, groupPath+"/prices", adminToken, body2)
	assertStatus(t, status, http.StatusCreated, raw)
	priced2 := mustDecode[struct {
		Models []modelResp `json:"models"`
	}](t, raw).Models
	priceIDs2 := []uint{priced2[0].CurrentPrice.ID, priced2[1].CurrentPrice.ID}
	usage := &model.LLMUsageLog{
		APIKeyID: 1, UserID: 1, ProviderModelID: group[1].ID, ServiceModelID: 1,
		PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2,
		PriceID: priceIDs2[1], PricingSource: model.PricingSourceComputed, FXRateMicros: 1_000_000,
	}
	usage.SetCountTowardQuota(false)
	if err := store.InsertUsageLog(ctx, usage); err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	for _, pid := range priceIDs2 {
		status, raw = doRequest(t, srv, http.MethodDelete, groupPath+"/prices/"+itoa(pid), adminToken, nil)
		assertStatus(t, status, http.StatusConflict, raw)
		if !strings.Contains(string(raw), "billed usage") {
			t.Fatalf("in-use delete error = %s", raw)
		}
	}
	for _, m := range group {
		status, raw = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(m.ID)+"/prices", adminToken, nil)
		assertStatus(t, status, http.StatusOK, raw)
		if got := mustDecode[priceListResp](t, raw); len(got.Prices) != 1 {
			t.Fatalf("variant %d prices after rejected delete = %+v", m.ID, got.Prices)
		}
	}
	for _, pid := range priceIDs2 {
		if rates, err := store.ListAIModelPriceRates(ctx, pid); err != nil || len(rates) != 1 {
			t.Fatalf("price %d rates after rejected delete = %+v err=%v, want 1", pid, rates, err)
		}
	}

	// price_id 不属于请求组时删除与纠错都应 404。
	otherBody := createGroupReqForModel("gpt-price-rates-other", []uint{c1.ID})
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, otherBody)
	assertStatus(t, status, http.StatusCreated, raw)
	other := mustDecode[modelGroupResp](t, raw).Models[0]
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(other.ID)+"/prices", adminToken, map[string]any{
		"effective_at": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), "currency": "CNY", "peak_hours": "{}",
		"base": validBase(), "rates": []map[string]any{},
	})
	assertStatus(t, status, http.StatusCreated, raw)
	otherPriceID := mustDecode[struct {
		Models []modelResp `json:"models"`
	}](t, raw).Models[0].CurrentPrice.ID
	status, raw = doRequest(t, srv, http.MethodDelete, groupPath+"/prices/"+itoa(otherPriceID), adminToken, nil)
	assertStatus(t, status, http.StatusNotFound, raw)
	status, raw = doRequest(t, srv, http.MethodPost, groupPath+"/prices/"+itoa(otherPriceID)+"/correct", adminToken, map[string]any{
		"peak_hours": "{}", "base": validBase(), "rates": []map[string]any{},
	})
	assertStatus(t, status, http.StatusNotFound, raw)

	// 删除整组时连带清理价目头与费率行。
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken,
		createGroupReqForModel("gpt-price-rates-cascade", []uint{c1.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	cascade := mustDecode[modelGroupResp](t, raw).Models[0]
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups/"+itoa(cascade.ID)+"/prices", adminToken, map[string]any{
		"effective_at": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), "currency": "CNY", "peak_hours": "{}",
		"base": validBase(), "rates": []map[string]any{{"component": "output", "period": "", "context_min_tokens": 0, "amount_nanos": "7"}},
	})
	assertStatus(t, status, http.StatusCreated, raw)
	cascadePriceID := mustDecode[struct {
		Models []modelResp `json:"models"`
	}](t, raw).Models[0].CurrentPrice.ID
	status, raw = doRequest(t, srv, http.MethodDelete, "/admin/provider-model-groups/"+itoa(cascade.ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if rates, err := store.ListAIModelPriceRates(ctx, cascadePriceID); err != nil || len(rates) != 0 {
		t.Fatalf("rates after group delete = %+v err=%v, want 0", rates, err)
	}
}

// TestModelGroups_PriceCorrection 覆盖组价目纠错：DTO 必填/不可变校验、跨变体重算用量、
// 缓存失效与响应计数。
func TestModelGroups_PriceCorrection(t *testing.T) {
	srv, store, src := newTestBillingServer(t)
	_, adminToken := seedAdmin(t, store)
	ctx := context.Background()
	c1 := createCredential(t, srv, adminToken, "gc-c1", []map[string]any{headerSecret("api_key", "sk-1")}, nil)
	c2 := createCredential(t, srv, adminToken, "gc-c2", []map[string]any{headerSecret("api_key", "sk-2")}, nil)
	groupBody := createGroupReqForModel("gpt-group-correct", []uint{c1.ID, c2.ID})
	groupBody["currency"] = "CNY"
	groupBody["enable_peak_pricing"] = false
	groupBody["use_upstream_cost"] = false
	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken, groupBody)
	assertStatus(t, status, http.StatusCreated, raw)
	group := mustDecode[modelGroupResp](t, raw).Models
	repID := group[0].ID
	groupPath := "/admin/provider-model-groups/" + itoa(repID)

	effective := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	status, raw = doRequest(t, srv, http.MethodPost, groupPath+"/prices", adminToken, map[string]any{
		"effective_at": effective, "currency": "CNY", "peak_hours": "{}",
		"base": map[string]any{
			"input_nanos": "0", "output_nanos": "1000000", "cache_read_nanos": "0", "cache_write_nanos": "0",
		},
		"rates": []map[string]any{},
	})
	assertStatus(t, status, http.StatusCreated, raw)
	priced := mustDecode[struct {
		Models []modelResp `json:"models"`
	}](t, raw).Models
	priceIDs := []uint{priced[0].CurrentPrice.ID, priced[1].CurrentPrice.ID}
	correctPath := groupPath + "/prices/" + itoa(priceIDs[0]) + "/correct"

	baseBody := func() map[string]any {
		return map[string]any{
			"peak_hours": "{}",
			"base": map[string]any{
				"input_nanos": "0", "output_nanos": "2000000", "cache_read_nanos": "0", "cache_write_nanos": "0",
			},
			"rates": []map[string]any{},
		}
	}
	for _, tc := range []struct {
		name  string
		patch map[string]any
	}{
		{"omitted peak_hours", map[string]any{"peak_hours": nil}},
		{"omitted base", map[string]any{"base": nil}},
		{"omitted rates", map[string]any{"rates": nil}},
		{"immutable currency", map[string]any{"currency": "USD"}},
		{"immutable effective_at", map[string]any{"effective_at": effective}},
		{"immutable provider_model_id", map[string]any{"provider_model_id": group[1].ID}},
		{"rate missing amount_nanos", map[string]any{"rates": []map[string]any{{"component": "output", "period": "", "context_min_tokens": 0}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := baseBody()
			for k, v := range tc.patch {
				if v == nil {
					delete(body, k)
				} else {
					body[k] = v
				}
			}
			status, raw := doRequest(t, srv, http.MethodPost, correctPath, adminToken, body)
			assertStatus(t, status, http.StatusBadRequest, raw)
		})
	}

	for i, pid := range priceIDs {
		t.Run("seed usage for variant "+itoa(uint(i)), func(t *testing.T) {
			entry := &model.LLMUsageLog{
				APIKeyID: uint(10 + i), UserID: uint(1 + i), ProviderModelID: group[i].ID, ServiceModelID: uint(20 + i),
				PromptTokens: 10, CompletionTokens: 100, TotalTokens: 110,
				PriceID: pid, PricingSource: model.PricingSourceComputed, FXRateMicros: 1_000_000,
				CostVendorNanos: 100, CostPlatformNanos: 100,
			}
			entry.SetCountTowardQuota(false)
			if err := store.InsertUsageLog(ctx, entry); err != nil {
				t.Fatalf("insert computed usage: %v", err)
			}
		})
	}
	upstream := &model.LLMUsageLog{
		APIKeyID: 99, UserID: 9, ProviderModelID: group[1].ID, ServiceModelID: 29,
		PromptTokens: 10, CompletionTokens: 100, TotalTokens: 110,
		PriceID: priceIDs[1], PricingSource: model.PricingSourceUpstream, FXRateMicros: 1_000_000,
		CostVendorNanos: 999999, CostPlatformNanos: 999999,
	}
	if err := store.InsertUsageLog(ctx, upstream); err != nil {
		t.Fatalf("insert upstream usage: %v", err)
	}
	for _, m := range group {
		if _, err := src.Prices(ctx, m.ID); err != nil {
			t.Fatalf("warm price cache for model %d: %v", m.ID, err)
		}
	}

	status, raw = doRequest(t, srv, http.MethodPost, correctPath, adminToken, map[string]any{
		"peak_hours": "{}",
		"base": map[string]any{
			"input_nanos": "0", "output_nanos": "2000000", "cache_read_nanos": "0", "cache_write_nanos": "0",
		},
		"rates": []map[string]any{
			{"component": "output", "period": "", "context_min_tokens": 0, "amount_nanos": "3000000"},
		},
	})
	assertStatus(t, status, http.StatusOK, raw)
	got := mustDecode[struct {
		Models               []modelResp `json:"models"`
		AffectedUsageCount   int64       `json:"affected_usage_count"`
		SkippedUpstreamCount int64       `json:"skipped_upstream_count"`
		ResyncedUsageCount   int64       `json:"resynced_usage_count"`
	}](t, raw)
	if got.AffectedUsageCount != 2 || got.SkippedUpstreamCount != 1 || got.ResyncedUsageCount != 0 {
		t.Fatalf("correction counts = %+v, want affected=2 skipped=1 resynced=0", got)
	}
	if len(got.Models) != 2 {
		t.Fatalf("corrected models = %+v, want 2", got.Models)
	}
	for i, m := range got.Models {
		p := m.CurrentPrice
		if p == nil || p.Base.OutputNanos != 2_000_000 || len(p.Rates) != 1 || p.Rates[0].AmountNanos != 3_000_000 {
			t.Fatalf("corrected model %d current_price = %+v", i, p)
		}
		snaps, err := store.ListUsageLogsByPriceSource(ctx, priceIDs[i], model.PricingSourceComputed, 0, 10)
		if err != nil || len(snaps) != 1 || snaps[0].CostVendorNanos != 300 || snaps[0].CostPlatformNanos != 300 {
			t.Fatalf("variant %d usage after correction = %+v err=%v, want 300/300", i, snaps, err)
		}
		price, err := src.Prices(ctx, group[i].ID)
		if err != nil || len(price) != 1 || price[0].Base.Output != 2_000_000 ||
			len(price[0].Rates) != 1 || price[0].Rates[0].AmountNanos != 3_000_000 {
			t.Fatalf("variant %d cached prices = %+v err=%v", i, price, err)
		}
	}
	upstreamRows, err := store.ListUsageLogsByPriceSource(ctx, priceIDs[1], model.PricingSourceUpstream, 0, 10)
	if err != nil || len(upstreamRows) != 1 || upstreamRows[0].CostVendorNanos != 999999 {
		t.Fatalf("upstream usage after correction = %+v err=%v", upstreamRows, err)
	}
}

func TestDeleteModelGroupCascadesEmptyAutoServiceModel(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	c1 := createCredential(t, srv, adminToken, "cascade-c1",
		[]map[string]any{headerSecret("api_key", "sk-1")}, nil)
	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-model-groups", adminToken,
		createGroupReqForModel("cascade-group", []uint{c1.ID}))
	assertStatus(t, status, http.StatusCreated, raw)
	created := mustDecode[modelGroupResp](t, raw)
	if len(created.Models) != 1 {
		t.Fatalf("group models = %+v", created.Models)
	}
	svc, err := store.GetServiceModelByNameKey(context.Background(),
		model.NormalizeServiceModelName("openai/cascade-group"))
	if err != nil {
		t.Fatalf("auto service model not created: %v", err)
	}
	status, raw = doRequest(t, srv, http.MethodDelete,
		"/admin/provider-model-groups/"+itoa(created.Models[0].ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, raw)
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/service-models/"+itoa(svc.ID), adminToken, nil)
	assertStatus(t, status, http.StatusNotFound, raw)
}
