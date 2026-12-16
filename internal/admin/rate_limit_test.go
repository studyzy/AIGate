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
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"aigate/internal/admin"
	"aigate/internal/billing"
	"aigate/internal/model"
	"aigate/internal/userapi"
)

// rateLimitModelResp 是本文件用例专用的上游模型响应视图（只看限流字段）。
type rateLimitModelResp struct {
	ID       uint `json:"id"`
	RPMLimit int  `json:"rpm_limit"`
	TPMLimit int  `json:"tpm_limit"`
}

type rateLimitModelListResp struct {
	Models []rateLimitModelResp `json:"models"`
}

// newRateLimitServer 在同一份库上装配管理面与用户面，用于断言用户面只读响应也带上限流字段。
func newRateLimitServer(t *testing.T) (*httptest.Server, *model.Store, string, uint, string) {
	t.Helper()
	store := newTestStore(t)
	_, adminToken := seedAdmin(t, store)
	ownerID, userToken := seedUser(t, store, "owner", model.RoleUser, true)
	mux := http.NewServeMux()
	admin.Register(mux, store, billing.NewStoreSource(store), nil, nil, nil)
	userapi.Register(mux, store)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, store, adminToken, ownerID, userToken
}

// assertKeyLimits 断言密钥响应的四个限流字段。
func assertKeyLimits(t *testing.T, got keyResp, rpm, tpm int, modelRPM, modelTPM map[string]int) {
	t.Helper()
	if got.RPMLimit != rpm || got.TPMLimit != tpm {
		t.Errorf("scalar limits = (%d, %d), want (%d, %d)", got.RPMLimit, got.TPMLimit, rpm, tpm)
	}
	if !reflect.DeepEqual(got.ModelRPMLimit, modelRPM) {
		t.Errorf("model_rpm_limit = %v, want %v", got.ModelRPMLimit, modelRPM)
	}
	if !reflect.DeepEqual(got.ModelTPMLimit, modelTPM) {
		t.Errorf("model_tpm_limit = %v, want %v", got.ModelTPMLimit, modelTPM)
	}
}

// TestRateLimit_KeyCreateAndEcho 覆盖创建回显、管理面列表与用户面只读响应。
func TestRateLimit_KeyCreateAndEcho(t *testing.T) {
	srv, _, adminToken, ownerID, userToken := newRateLimitServer(t)
	createServiceModel(t, srv, adminToken, "svc-a")

	status, body := doRequest(t, srv, http.MethodPost, "/admin/keys", adminToken, map[string]any{
		"name":            "limited",
		"user_id":         ownerID,
		"rpm_limit":       3,
		"tpm_limit":       100,
		"model_rpm_limit": map[string]int{"svc-a": 2},
		"model_tpm_limit": map[string]int{"svc-a": 50},
	})
	assertStatus(t, status, http.StatusCreated, body)
	created := mustDecode[keyResp](t, body)
	assertKeyLimits(t, created, 3, 100, map[string]int{"svc-a": 2}, map[string]int{"svc-a": 50})

	// 第二把密钥不配置限流：两张映射必须是 {} 而不是 null。
	status, body = doRequest(t, srv, http.MethodPost, "/admin/keys", adminToken, map[string]any{
		"name": "unlimited", "user_id": ownerID,
	})
	assertStatus(t, status, http.StatusCreated, body)
	unlimited := mustDecode[keyResp](t, body)
	assertKeyLimits(t, unlimited, 0, 0, map[string]int{}, map[string]int{})

	status, body = doRequest(t, srv, http.MethodGet, "/admin/keys", adminToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	if strings.Contains(string(body), `"model_rpm_limit":null`) || strings.Contains(string(body), `"model_tpm_limit":null`) {
		t.Fatalf("key list serialized empty limits as null: %s", body)
	}
	list := mustDecode[keyListResp](t, body)
	if len(list.Keys) != 2 {
		t.Fatalf("key list = %d entries, want 2", len(list.Keys))
	}
	for i := range list.Keys {
		if list.Keys[i].ID == created.ID {
			assertKeyLimits(t, list.Keys[i], 3, 100, map[string]int{"svc-a": 2}, map[string]int{"svc-a": 50})
		}
		if list.Keys[i].ID == unlimited.ID {
			assertKeyLimits(t, list.Keys[i], 0, 0, map[string]int{}, map[string]int{})
		}
	}

	status, body = doRequest(t, srv, http.MethodGet, "/admin/keys/"+itoa(created.ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	assertKeyLimits(t, mustDecode[keyResp](t, body), 3, 100,
		map[string]int{"svc-a": 2}, map[string]int{"svc-a": 50})

	// 用户面不改写请求/响应结构，但只读视图应自然带上管理员设置的限流值。
	status, body = doRequest(t, srv, http.MethodGet, "/api/user/keys", userToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	userList := mustDecode[keyListResp](t, body)
	if len(userList.Keys) != 2 {
		t.Fatalf("user key list = %d entries, want 2", len(userList.Keys))
	}
	for i := range userList.Keys {
		if userList.Keys[i].ID == created.ID {
			assertKeyLimits(t, userList.Keys[i], 3, 100,
				map[string]int{"svc-a": 2}, map[string]int{"svc-a": 50})
			return
		}
	}
	t.Fatal("created key missing from user key list")
}

// TestRateLimit_KeyValidation 覆盖负值、空名、未知下游名的 400 文案，以及拒绝后不留半更新。
func TestRateLimit_KeyValidation(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ownerID := seedOwner(t, store)
	createServiceModel(t, srv, adminToken, "svc-a")

	cases := []struct {
		name string
		body map[string]any
		want string
	}{
		{"negative rpm_limit", map[string]any{"rpm_limit": -1}, "rpm_limit must not be negative"},
		{"negative tpm_limit", map[string]any{"tpm_limit": -1}, "tpm_limit must not be negative"},
		{"negative model_rpm_limit", map[string]any{"model_rpm_limit": map[string]int{"svc-a": -1}}, "model_rpm_limit must not be negative"},
		{"negative model_tpm_limit", map[string]any{"model_tpm_limit": map[string]int{"svc-a": -1}}, "model_tpm_limit must not be negative"},
		{"empty model_rpm_limit key", map[string]any{"model_rpm_limit": map[string]int{"": 1}}, "model_rpm_limit key must not be empty"},
		{"empty model_tpm_limit key", map[string]any{"model_tpm_limit": map[string]int{"": 1}}, "model_tpm_limit key must not be empty"},
		{"unknown model_rpm_limit", map[string]any{"model_rpm_limit": map[string]int{"nope": 1}}, `unknown service model "nope"`},
		{"unknown model_tpm_limit", map[string]any{"model_tpm_limit": map[string]int{"nope": 1}}, `unknown service model "nope"`},
	}
	for _, tc := range cases {
		t.Run("create "+tc.name, func(t *testing.T) {
			payload := map[string]any{"name": "k", "user_id": ownerID}
			for k, v := range tc.body {
				payload[k] = v
			}
			status, body := doRequest(t, srv, http.MethodPost, "/admin/keys", adminToken, payload)
			assertStatus(t, status, http.StatusBadRequest, body)
			if msg := decodeError(t, body).Error.Message; !strings.Contains(msg, tc.want) {
				t.Errorf("error = %q, want containing %q", msg, tc.want)
			}
		})
	}

	// 用一把带合法配置的密钥验证局部更新的校验与「无半更新」。
	created := createKey(t, srv, adminToken, ownerID, nil)
	path := "/admin/keys/" + itoa(created.ID)
	status, body := doRequest(t, srv, http.MethodPut, path, adminToken, map[string]any{
		"rpm_limit": 4, "tpm_limit": 40, "model_rpm_limit": map[string]int{"svc-a": 6},
	})
	assertStatus(t, status, http.StatusOK, body)
	assertKeyLimits(t, mustDecode[keyResp](t, body), 4, 40, map[string]int{"svc-a": 6}, map[string]int{})

	for _, tc := range cases {
		t.Run("update "+tc.name, func(t *testing.T) {
			payload := map[string]any{"name": "changed", "tpm_limit": 99}
			for k, v := range tc.body {
				payload[k] = v
			}
			status, body := doRequest(t, srv, http.MethodPut, path, adminToken, payload)
			assertStatus(t, status, http.StatusBadRequest, body)
			if msg := decodeError(t, body).Error.Message; !strings.Contains(msg, tc.want) {
				t.Errorf("error = %q, want containing %q", msg, tc.want)
			}
		})
	}
	status, body = doRequest(t, srv, http.MethodGet, path, adminToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[keyResp](t, body)
	if got.Name != created.Name || got.TPMLimit != 40 {
		t.Errorf("rejected update left partial state: name=%q tpm_limit=%d", got.Name, got.TPMLimit)
	}
	assertKeyLimits(t, got, 4, 40, map[string]int{"svc-a": 6}, map[string]int{})
}

// TestRateLimit_KeyUpdatePerMetricReplace 覆盖按指标整体替换、另一指标保持与空行删除。
func TestRateLimit_KeyUpdatePerMetricReplace(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ownerID := seedOwner(t, store)
	createServiceModel(t, srv, adminToken, "svc-a")
	createServiceModel(t, srv, adminToken, "svc-b")

	status, body := doRequest(t, srv, http.MethodPost, "/admin/keys", adminToken, map[string]any{
		"name":            "k",
		"user_id":         ownerID,
		"model_rpm_limit": map[string]int{"svc-a": 2, "svc-b": 3},
		"model_tpm_limit": map[string]int{"svc-a": 50, "svc-b": 60},
	})
	assertStatus(t, status, http.StatusCreated, body)
	created := mustDecode[keyResp](t, body)
	path := "/admin/keys/" + itoa(created.ID)

	// 只替换 RPM：svc-a 的 rpm 清 0，两个模型的 tpm 保持。
	status, body = doRequest(t, srv, http.MethodPut, path, adminToken, map[string]any{
		"model_rpm_limit": map[string]int{"svc-b": 7},
	})
	assertStatus(t, status, http.StatusOK, body)
	assertKeyLimits(t, mustDecode[keyResp](t, body), 0, 0,
		map[string]int{"svc-b": 7}, map[string]int{"svc-a": 50, "svc-b": 60})

	status, body = doRequest(t, srv, http.MethodGet, "/admin/keys", adminToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	list := mustDecode[keyListResp](t, body)
	if len(list.Keys) != 1 {
		t.Fatalf("key list = %d entries, want 1", len(list.Keys))
	}
	assertKeyLimits(t, list.Keys[0], 0, 0,
		map[string]int{"svc-b": 7}, map[string]int{"svc-a": 50, "svc-b": 60})

	rows, err := store.ListAPIKeyModelRateLimits(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("ListAPIKeyModelRateLimits: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rate limit rows = %d, want 2 (svc-a still has tpm)", len(rows))
	}

	// 提供空映射清空 RPM；TPM 未受影响。
	status, body = doRequest(t, srv, http.MethodPut, path, adminToken, map[string]any{
		"model_rpm_limit": map[string]int{},
	})
	assertStatus(t, status, http.StatusOK, body)
	assertKeyLimits(t, mustDecode[keyResp](t, body), 0, 0,
		map[string]int{}, map[string]int{"svc-a": 50, "svc-b": 60})

	// 两个指标皆 0 的模型不应留下行。
	status, body = doRequest(t, srv, http.MethodPut, path, adminToken, map[string]any{
		"model_tpm_limit": map[string]int{},
	})
	assertStatus(t, status, http.StatusOK, body)
	assertKeyLimits(t, mustDecode[keyResp](t, body), 0, 0, map[string]int{}, map[string]int{})
	rows, err = store.ListAPIKeyModelRateLimits(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("ListAPIKeyModelRateLimits: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("rate limit rows = %+v, want empty", rows)
	}
}

// TestRateLimit_KeyRenameKeepsConfig 覆盖归一化名解析与「按下游模型 ID 存储、改名不丢配置」。
func TestRateLimit_KeyRenameKeepsConfig(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ownerID := seedOwner(t, store)
	svc := createServiceModel(t, srv, adminToken, "svc-a")

	// {"Svc/A":9} 归一化后命中 name_key=svc-a。
	status, body := doRequest(t, srv, http.MethodPost, "/admin/keys", adminToken, map[string]any{
		"name": "k", "user_id": ownerID,
		"model_rpm_limit": map[string]int{"Svc/A": 9},
	})
	assertStatus(t, status, http.StatusCreated, body)
	created := mustDecode[keyResp](t, body)
	assertKeyLimits(t, created, 0, 0, map[string]int{"svc-a": 9}, map[string]int{})

	// 下游改名后限流行仍按 service_model_id 命中，回显用新名且值不变。
	status, body = doRequest(t, srv, http.MethodPut, "/admin/service-models/"+itoa(svc.ID), adminToken,
		map[string]any{"name": "renamed-svc"})
	assertStatus(t, status, http.StatusOK, body)

	status, body = doRequest(t, srv, http.MethodGet, "/admin/keys", adminToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	list := mustDecode[keyListResp](t, body)
	if len(list.Keys) != 1 {
		t.Fatalf("key list = %d entries, want 1", len(list.Keys))
	}
	assertKeyLimits(t, list.Keys[0], 0, 0, map[string]int{"renamed-svc": 9}, map[string]int{})

	status, body = doRequest(t, srv, http.MethodGet, "/admin/keys/"+itoa(created.ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	assertKeyLimits(t, mustDecode[keyResp](t, body), 0, 0, map[string]int{"renamed-svc": 9}, map[string]int{})

	rows, err := store.ListAPIKeyModelRateLimits(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("ListAPIKeyModelRateLimits: %v", err)
	}
	if len(rows) != 1 || rows[0].ServiceModelID != svc.ID || rows[0].RPMLimit != 9 {
		t.Fatalf("rate limit rows = %+v, want one row for service model %d with rpm 9", rows, svc.ID)
	}
}

// TestRateLimit_ProviderModelCRUD 覆盖上游模型限流字段的创建回显、清零与负值校验。
func TestRateLimit_ProviderModelCRUD(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)
	base := map[string]any{
		"provider":   "mock",
		"model_id":   "gpt-limit",
		"model_name": "gpt-limit",
		"url":        "https://upstream.example/v1",
		"model_type": model.ModelTypeOpenAI,
	}
	payload := map[string]any{"rpm_limit": 5, "tpm_limit": 500}
	for k, v := range base {
		payload[k] = v
	}
	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models", adminToken, payload)
	assertStatus(t, status, http.StatusCreated, body)
	created := mustDecode[rateLimitModelResp](t, body)
	if created.RPMLimit != 5 || created.TPMLimit != 500 {
		t.Fatalf("create echo = (%d, %d), want (5, 500)", created.RPMLimit, created.TPMLimit)
	}

	status, body = doRequest(t, srv, http.MethodGet, "/admin/provider-models", adminToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	list := mustDecode[rateLimitModelListResp](t, body)
	if len(list.Models) != 1 || list.Models[0].RPMLimit != 5 || list.Models[0].TPMLimit != 500 {
		t.Fatalf("list = %+v, want one model with (5, 500)", list.Models)
	}

	path := "/admin/provider-models/" + itoa(created.ID)
	status, body = doRequest(t, srv, http.MethodPut, path, adminToken, map[string]any{
		"rpm_limit": 0, "tpm_limit": 0,
	})
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[rateLimitModelResp](t, body); got.RPMLimit != 0 || got.TPMLimit != 0 {
		t.Errorf("clear echo = (%d, %d), want (0, 0)", got.RPMLimit, got.TPMLimit)
	}
	status, body = doRequest(t, srv, http.MethodGet, path, adminToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[rateLimitModelResp](t, body); got.RPMLimit != 0 || got.TPMLimit != 0 {
		t.Errorf("after clear = (%d, %d), want (0, 0)", got.RPMLimit, got.TPMLimit)
	}

	for _, tc := range []struct {
		name, field string
		method      string
	}{
		{"create negative rpm_limit", "rpm_limit", http.MethodPost},
		{"create negative tpm_limit", "tpm_limit", http.MethodPost},
		{"update negative rpm_limit", "rpm_limit", http.MethodPut},
		{"update negative tpm_limit", "tpm_limit", http.MethodPut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := map[string]any{tc.field: -1}
			target, method := "/admin/provider-models", tc.method
			if method == http.MethodPut {
				target = path
			} else {
				for k, v := range base {
					bad[k] = v
				}
			}
			status, body := doRequest(t, srv, method, target, adminToken, bad)
			assertStatus(t, status, http.StatusBadRequest, body)
			if msg := decodeError(t, body).Error.Message; !strings.Contains(msg, tc.field) {
				t.Errorf("error = %q, want containing %q", msg, tc.field)
			}
		})
	}
}
