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

// 管理面模型端点的新契约：/admin/provider-models（原 /admin/models）与
// /admin/service-models（下游对外模型 + 关联边 + 策略 + 预览），以及删除引用检查。
//
// 这些用例都经 admin.Register + httptest 走真实 HTTP，只依赖导出接口。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aigate/internal/admin"
	"aigate/internal/dto"
	"aigate/internal/model"
)

// stubStrategies 是测试用的策略能力：只认 decision，并拒绝未知字段。
type stubStrategies struct{}

func (stubStrategies) List() []dto.RouterStrategy {
	return []dto.RouterStrategy{{Name: "decision", Title: "Decision", Fields: []dto.RouterStrategyField{
		{Key: "decision_model_id", Type: "model", Title: "Decision model", Required: true},
	}}}
}

func (stubStrategies) ValidateConfig(ctx context.Context, strategy, raw string) (json.RawMessage, error) {
	if strategy != "decision" {
		return nil, errors.New("unknown routing strategy: " + strategy)
	}
	var cfg map[string]any
	if raw == "" {
		raw = "{}"
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, err
	}
	known := map[string]bool{"decision_model_id": true, "max_candidates": true, "short_circuit_enabled": true}
	for k := range cfg {
		if !known[k] {
			return nil, errors.New("invalid config: unknown field " + k)
		}
	}
	if _, ok := cfg["decision_model_id"]; !ok {
		return nil, errors.New("invalid config: decision_model_id is required")
	}
	return json.RawMessage(raw), nil
}

// withStrategies 注入测试用策略能力，并在用例结束后清空（全局状态，用例间必须隔离）。
func withStrategies(t *testing.T) {
	t.Helper()
	admin.SetServiceModelStrategies(stubStrategies{})
	t.Cleanup(func() { admin.SetServiceModelStrategies(nil) })
}

// stubPreviewer 是测试用的预览能力：固定返回一个上游选择结果。
type stubPreviewer struct{}

func (stubPreviewer) Preview(
	ctx context.Context, serviceModelID, keyID uint, reqBody map[string]any,
) (dto.RouterPreviewResult, error) {
	return dto.RouterPreviewResult{
		ServiceModelID:  serviceModelID,
		Strategy:        "decision",
		ProviderModelID: 7,
		ModelID:         "upstream-7",
		ModelName:       "Upstream 7",
		Cause:           "cheapest",
	}, nil
}

func withPreviewer(t *testing.T) {
	t.Helper()
	admin.SetServiceModelPreviewer(stubPreviewer{})
	t.Cleanup(func() { admin.SetServiceModelPreviewer(nil) })
}

// serviceModelResp 是下游模型的对外表示。
type serviceModelResp struct {
	ID                  uint     `json:"id"`
	Kind                string   `json:"kind"`
	ProtocolType        string   `json:"protocol_type"`
	Name                string   `json:"name"`
	NameKey             string   `json:"name_key"`
	DisplayName         string   `json:"display_name"`
	Description         string   `json:"description"`
	Enabled             bool     `json:"enabled"`
	RoutingStrategy     string   `json:"routing_strategy"`
	RoutingStrategyArgs string   `json:"routing_strategy_args"`
	ContextWindow       int      `json:"context_window"`
	MaxOutputTokens     int      `json:"max_output_tokens"`
	SupportsImage       bool     `json:"supports_image"`
	EffortLevels        []string `json:"effort_levels"`
	CreatedAt           string   `json:"created_at"`
	UpdatedAt           string   `json:"updated_at"`
}

type serviceModelListResp struct {
	ServiceModels []serviceModelResp `json:"service_models"` // renamed:asserts-absence
}

// serviceModelTargetResp 是关联边的对外表示。
type serviceModelTargetResp struct {
	ID              uint   `json:"id"`
	ServiceModelID  uint   `json:"service_model_id"`
	ProviderModelID uint   `json:"provider_model_id"`
	Scope           string `json:"scope"`
	ScopeID         uint   `json:"scope_id"`
	Priority        int    `json:"priority"`
	Enabled         bool   `json:"enabled"`
	AutoCreated     bool   `json:"auto_created"`
}

type serviceModelTargetsResp struct {
	Targets []serviceModelTargetResp `json:"targets"`
}

// serviceModelBody 构造一份合法的下游模型创建请求（decision 策略的最小配置）。
func serviceModelBody(name string) map[string]any {
	return map[string]any{
		"name":                  name,
		"routing_strategy":      "decision",
		"routing_strategy_args": `{"decision_model_id":1}`,
		"context_window":        128000,
		"max_output_tokens":     4096,
		"supports_image":        true,
		"effort_levels":         []string{"high", "low"},
	}
}

// createServiceModelBody 按给定请求体创建下游模型并返回创建响应（用于校验类用例）。
func createServiceModelBody(
	t *testing.T, srv *httptest.Server, token string, body map[string]any,
) serviceModelResp {
	t.Helper()
	status, raw := doRequest(t, srv, http.MethodPost, "/admin/service-models", token, body)
	assertStatus(t, status, http.StatusCreated, raw)
	return mustDecode[serviceModelResp](t, raw)
}

// ---------------------------------------------------------------------------
// 端点改名
// ---------------------------------------------------------------------------

// 新路径可用、旧路径彻底消失（不是 405 也不是 400，而是 404）。
func TestProviderModelsEndpointsRenamed(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)
	modelID := createModel(t, srv, adminToken, "gpt-renamed", model.ModelTypeOpenAI)

	status, body := doRequest(t, srv, http.MethodGet, "/admin/provider-models", adminToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	if list := mustDecode[modelListResp](t, body); len(list.Models) != 1 {
		t.Fatalf("provider-models list = %+v, want 1 row", list.Models)
	}
	status, body = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(modelID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, body)

	// 契约里不再有已退役的 BYOK 字段与 api_key。
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("decode provider model: %v", err)
	}
	for _, gone := range []string{"user_key_required", "api_key", "has_key"} { // renamed:asserts-absence
		if _, ok := raw[gone]; ok {
			t.Errorf("provider model response still exposes %q: %s", gone, body)
		}
	}

	// 旧路径一律 404（路由已删，不存在兼容别名）。
	legacy := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/admin/models"},
		{http.MethodGet, "/admin/models/" + itoa(modelID)},
		{http.MethodPost, "/admin/models"},
		{http.MethodPut, "/admin/models/" + itoa(modelID)},
		{http.MethodDelete, "/admin/models/" + itoa(modelID)},
		{http.MethodPost, "/admin/models/discover"},
		{http.MethodPost, "/admin/models/" + itoa(modelID) + "/connectivity"},
		{http.MethodGet, "/admin/models/" + itoa(modelID) + "/prices"},
		{http.MethodGet, "/admin/model-routers"},
		{http.MethodGet, "/admin/model-routers/strategies"},
		{http.MethodPost, "/admin/model-routers/1/preview"},
	}
	for _, tc := range legacy {
		status, body := doRequest(t, srv, tc.method, tc.path, adminToken, map[string]any{})
		if status != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404 (body=%s)", tc.method, tc.path, status, body)
		}
	}
}

// ---------------------------------------------------------------------------
// 下游模型 CRUD
// ---------------------------------------------------------------------------

func TestServiceModelsCRUD(t *testing.T) {
	withStrategies(t)
	srv, _, token := newAdminServer(t)

	created := createServiceModelBody(t, srv, token, serviceModelBody("Chat-A"))
	if created.ID == 0 || created.NameKey != "chat-a" || !created.Enabled {
		t.Fatalf("created = %+v, want id>0, name_key=chat-a, enabled", created)
	}
	if created.ContextWindow != 128000 || created.MaxOutputTokens != 4096 || !created.SupportsImage {
		t.Fatalf("capability fields = %+v", created)
	}
	if len(created.EffortLevels) != 2 || created.EffortLevels[0] != "low" {
		t.Fatalf("effort_levels = %v, want normalized ascending order", created.EffortLevels)
	}

	status, body := doRequest(t, srv, http.MethodGet, "/admin/service-models", token, nil)
	assertStatus(t, status, http.StatusOK, body)
	if list := mustDecode[serviceModelListResp](t, body); len(list.ServiceModels) != 1 {
		t.Fatalf("list = %+v, want 1 row", list.ServiceModels)
	}

	status, body = doRequest(t, srv, http.MethodGet, "/admin/service-models/"+itoa(created.ID), token, nil)
	assertStatus(t, status, http.StatusOK, body)

	// 改名后 name_key 同步重算。
	status, body = doRequest(t, srv, http.MethodPut, "/admin/service-models/"+itoa(created.ID), token,
		map[string]any{"name": "Chat-B", "enabled": false})
	assertStatus(t, status, http.StatusOK, body)
	updated := mustDecode[serviceModelResp](t, body)
	if updated.Name != "Chat-B" || updated.NameKey != "chat-b" || updated.Enabled {
		t.Fatalf("updated = %+v, want Chat-B/chat-b/disabled", updated)
	}

	// 校验：缺名字、缺策略、非法配置、未知策略、负能力值都是 400。
	bad := []map[string]any{
		{"routing_strategy": "decision", "routing_strategy_args": `{"decision_model_id":1}`},
		{"name": "x", "routing_strategy_args": "{}"},
		{"name": "x", "routing_strategy": "decision", "routing_strategy_args": "{not json"},
		{"name": "x", "routing_strategy": "nope", "routing_strategy_args": "{}"},
		{"name": "x", "routing_strategy": "decision", "routing_strategy_args": `{"unknown":1}`},
		{"name": "x", "routing_strategy": "decision", "routing_strategy_args": `{"decision_model_id":1}`,
			"context_window": -1},
		{"name": "x", "routing_strategy": "decision", "routing_strategy_args": `{"decision_model_id":1}`,
			"effort_levels": []string{"bogus"}},
	}
	for i, payload := range bad {
		status, body := doRequest(t, srv, http.MethodPost, "/admin/service-models", token, payload)
		if status != http.StatusBadRequest {
			t.Errorf("case %d: status = %d, want 400 (body=%s)", i, status, body)
		}
	}

	status, body = doRequest(t, srv, http.MethodDelete, "/admin/service-models/"+itoa(created.ID), token, nil)
	if status != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204 (body=%s)", status, body)
	}
	status, body = doRequest(t, srv, http.MethodGet, "/admin/service-models/"+itoa(created.ID), token, nil)
	assertStatus(t, status, http.StatusNotFound, body)
}

// 归一化后同名的下游名冲突必须 409（不是 400、不是 500）。
func TestServiceModelsNameKeyConflict(t *testing.T) {
	withStrategies(t)
	srv, _, token := newAdminServer(t)

	createServiceModelBody(t, srv, token, serviceModelBody("Chat-A"))
	for _, name := range []string{"chat-a", "CHAT-A", " chat-a "} {
		status, body := doRequest(t, srv, http.MethodPost, "/admin/service-models", token, serviceModelBody(name))
		if status != http.StatusConflict {
			t.Errorf("create %q = %d, want 409 (body=%s)", name, status, body)
		}
	}
	// 更新撞名同样 409，且原行不变。
	other := createServiceModelBody(t, srv, token, serviceModelBody("Chat-B"))
	status, body := doRequest(t, srv, http.MethodPut, "/admin/service-models/"+itoa(other.ID), token,
		map[string]any{"name": "chat-a"})
	if status != http.StatusConflict {
		t.Fatalf("rename onto existing name_key = %d, want 409 (body=%s)", status, body)
	}
	status, body = doRequest(t, srv, http.MethodGet, "/admin/service-models/"+itoa(other.ID), token, nil)
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[serviceModelResp](t, body); got.Name != "Chat-B" {
		t.Fatalf("name changed by rejected update: %+v", got)
	}
}

// ---------------------------------------------------------------------------
// 关联边
// ---------------------------------------------------------------------------

func TestServiceModelsTargetsEndpoint(t *testing.T) {
	withStrategies(t)
	srv, store, token := newAdminServer(t)
	svc := createServiceModelBody(t, srv, token, serviceModelBody("Chat-Targets"))
	upA := createModel(t, srv, token, "up-a", model.ModelTypeOpenAI)
	upB := createModel(t, srv, token, "up-b", model.ModelTypeOpenAI)

	base := "/admin/service-models/" + itoa(svc.ID) + "/targets"
	status, body := doRequest(t, srv, http.MethodPost, base, token, map[string]any{
		"provider_model_id": upA,
		"priority":          10,
	})
	assertStatus(t, status, http.StatusCreated, body)
	first := mustDecode[serviceModelTargetResp](t, body)
	if first.ServiceModelID != svc.ID || first.ProviderModelID != upA || first.Scope != "global" ||
		first.Priority != 10 || !first.Enabled {
		t.Fatalf("created target = %+v", first)
	}

	// 重复四元组 → 409。
	status, body = doRequest(t, srv, http.MethodPost, base, token, map[string]any{
		"provider_model_id": upA,
		"priority":          99,
	})
	if status != http.StatusConflict {
		t.Fatalf("duplicate quadruple = %d, want 409 (body=%s)", status, body)
	}

	// 第二条边：作用域为 key（scope_id 取真实密钥 ID）。
	ownerID := seedOwner(t, store)
	key := createKey(t, srv, token, ownerID, nil)
	status, body = doRequest(t, srv, http.MethodPost, base, token, map[string]any{
		"provider_model_id": upB,
		"scope":             "key",
		"scope_id":          key.ID,
		"priority":          5,
	})
	assertStatus(t, status, http.StatusCreated, body)
	second := mustDecode[serviceModelTargetResp](t, body)
	if second.Scope != "key" || second.ScopeID != key.ID {
		t.Fatalf("scoped target = %+v", second)
	}

	status, body = doRequest(t, srv, http.MethodGet, base, token, nil)
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[serviceModelTargetsResp](t, body)
	if len(got.Targets) != 2 {
		t.Fatalf("targets = %+v, want 2", got.Targets)
	}
	// 全量按 (priority, provider_model_id) 排序：priority 5 在前。
	if got.Targets[0].ID != second.ID || got.Targets[1].ID != first.ID {
		t.Fatalf("targets order = %+v, want priority ascending", got.Targets)
	}

	// 改边：priority/enabled。
	targetPath := "/admin/service-models/" + itoa(svc.ID) + "/targets/" + itoa(first.ID)
	status, body = doRequest(t, srv, http.MethodPut, targetPath, token,
		map[string]any{"priority": 1, "enabled": false})
	assertStatus(t, status, http.StatusOK, body)
	if updated := mustDecode[serviceModelTargetResp](t, body); updated.Priority != 1 || updated.Enabled {
		t.Fatalf("updated target = %+v", updated)
	}

	// 校验：非 global 缺 scope_id → 400；未知 provider model → 400；非法作用域 → 400。
	status, body = doRequest(t, srv, http.MethodPost, base, token, map[string]any{
		"provider_model_id": upA, "scope": "user",
	})
	assertStatus(t, status, http.StatusBadRequest, body)
	status, body = doRequest(t, srv, http.MethodPost, base, token, map[string]any{
		"provider_model_id": 999999,
	})
	assertStatus(t, status, http.StatusBadRequest, body)
	status, body = doRequest(t, srv, http.MethodPost, base, token, map[string]any{
		"provider_model_id": upA, "scope": "tenant", "scope_id": 1,
	})
	assertStatus(t, status, http.StatusBadRequest, body)

	// 更新路径的作用域校验与创建路径同口径：非法作用域必须 400（不是 500）。
	putBad := []struct {
		name string
		body map[string]any
	}{
		{"non-global scope without scope_id", map[string]any{"scope": "user"}},
		{"unknown scope", map[string]any{"scope": "tenant"}},
		{"user scope with zero scope_id", map[string]any{"scope": "user", "scope_id": 0}},
	}
	for _, tc := range putBad {
		status, body := doRequest(t, srv, http.MethodPut, targetPath, token, tc.body)
		if status != http.StatusBadRequest {
			t.Errorf("PUT %s: status = %d, want 400 (body=%s)", tc.name, status, body)
		}
	}
	// 非法更新不得改动原行。
	status, body = doRequest(t, srv, http.MethodGet, base, token, nil)
	assertStatus(t, status, http.StatusOK, body)
	for _, row := range mustDecode[serviceModelTargetsResp](t, body).Targets {
		if row.ID == first.ID && (row.Scope != "global" || row.ScopeID != 0) {
			t.Errorf("rejected scope update changed the row: %+v", row)
		}
	}
	// 合法的 scope 变更仍然生效。
	status, body = doRequest(t, srv, http.MethodPut, targetPath, token,
		map[string]any{"scope": "key", "scope_id": key.ID})
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[serviceModelTargetResp](t, body); got.Scope != "key" || got.ScopeID != key.ID {
		t.Errorf("valid scope update = %+v, want key/%d", got, key.ID)
	}

	// 删边（同一路径前缀），重复删除 404。
	status, body = doRequest(t, srv, http.MethodDelete, targetPath, token, nil)
	if status != http.StatusNoContent {
		t.Fatalf("delete target = %d, want 204 (body=%s)", status, body)
	}
	status, body = doRequest(t, srv, http.MethodDelete, targetPath, token, nil)
	assertStatus(t, status, http.StatusNotFound, body)
}

// auto_created 由系统维护，写入接口不得修改它。
func TestServiceModelTargetsAutoCreatedReadOnly(t *testing.T) {
	withStrategies(t)
	srv, _, token := newAdminServer(t)
	pmID := createModel(t, srv, token, "up-w", model.ModelTypeOpenAI)
	svc := createServiceModelBody(t, srv, token, serviceModelBody("svc-w"))
	base := "/admin/service-models/" + itoa(svc.ID) + "/targets"

	status, raw := doRequest(t, srv, http.MethodPost, base, token, map[string]any{
		"provider_model_id": pmID, "auto_created": true,
	})
	assertStatus(t, status, http.StatusCreated, raw)
	created := mustDecode[serviceModelTargetResp](t, raw)
	if created.AutoCreated {
		t.Fatalf("created target = %+v, auto_created must be read-only false", created)
	}

	// 更新不能把 auto_created 改成 true。
	path := base + "/" + itoa(created.ID)
	status, raw = doRequest(t, srv, http.MethodPut, path, token, map[string]any{"auto_created": true})
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[serviceModelTargetResp](t, raw); got.AutoCreated {
		t.Fatalf("updated target = %+v, auto_created changed", got)
	}
}

// 响应必须真实暴露 auto_created：库里的 true 要原样读出，且写入接口不能把它改回 false。
func TestServiceModelTargetsAutoCreatedExposed(t *testing.T) {
	withStrategies(t)
	srv, store, token := newAdminServer(t)
	svc := createServiceModelBody(t, srv, token, serviceModelBody("svc-auto"))
	up := createModel(t, srv, token, "up-auto", model.ModelTypeOpenAI)
	base := "/admin/service-models/" + itoa(svc.ID) + "/targets"

	// 手工创建的边：响应里必须带 auto_created=false 字段。
	status, raw := doRequest(t, srv, http.MethodPost, base, token, map[string]any{
		"provider_model_id": up,
	})
	assertStatus(t, status, http.StatusCreated, raw)
	var rawCreate map[string]any
	if err := json.Unmarshal(raw, &rawCreate); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	if v, ok := rawCreate["auto_created"]; !ok || v != false {
		t.Fatalf("created target body = %s, want auto_created=false present", raw)
	}

	// 自动创建流程落库的边：列表/更新响应都必须回显 true。
	auto := &model.AIModelTarget{
		RouterID:    svc.ID,
		UpstreamID:  up,
		Scope:       "key",
		ScopeID:     42,
		AutoCreated: true,
		Enabled:     true,
	}
	if err := store.CreateAIModelTarget(context.Background(), auto); err != nil {
		t.Fatalf("seed auto-created target: %v", err)
	}
	status, raw = doRequest(t, srv, http.MethodGet, base, token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	var found *serviceModelTargetResp
	targets := mustDecode[serviceModelTargetsResp](t, raw).Targets
	for i := range targets {
		if targets[i].ID == auto.ID {
			found = &targets[i]
		}
	}
	if found == nil || !found.AutoCreated {
		t.Fatalf("list targets = %+v, want target %d with auto_created=true", targets, auto.ID)
	}

	// 更新不能把系统维护的 true 改成 false。
	path := base + "/" + itoa(auto.ID)
	status, raw = doRequest(t, srv, http.MethodPut, path, token, map[string]any{"auto_created": false})
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[serviceModelTargetResp](t, raw); !got.AutoCreated {
		t.Fatalf("updated target = %+v, auto_created must stay true", got)
	}
}

// ---------------------------------------------------------------------------
// 策略目录与预览
// ---------------------------------------------------------------------------

func TestServiceModelsStrategiesEndpoint(t *testing.T) {
	srv, _, token := newAdminServer(t)

	// 未装配策略能力时明确 503（语义诚实，不假装没有策略）。
	status, body := doRequest(t, srv, http.MethodGet, "/admin/service-models/strategies", token, nil)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 without injected strategies (body=%s)", status, body)
	}

	withStrategies(t)
	status, body = doRequest(t, srv, http.MethodGet, "/admin/service-models/strategies", token, nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", status, body)
	}
	var out struct {
		Strategies []dto.RouterStrategy `json:"strategies"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Strategies) != 1 || out.Strategies[0].Name != "decision" {
		t.Fatalf("strategies = %+v, want one decision strategy", out.Strategies)
	}
	if len(out.Strategies[0].Fields) == 0 {
		t.Fatal("strategy should publish its config fields for the console to render")
	}
}

func TestServiceModelsPreviewEndpoint(t *testing.T) {
	withStrategies(t)
	srv, _, token := newAdminServer(t)
	svc := createServiceModelBody(t, srv, token, serviceModelBody("Chat-Preview"))
	path := "/admin/service-models/" + itoa(svc.ID) + "/preview"
	payload := map[string]any{"api_key_id": 3, "request": map[string]any{"messages": []any{}}}

	// 未装配预览能力 → 503。
	status, body := doRequest(t, srv, http.MethodPost, path, token, payload)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 without injected previewer (body=%s)", status, body)
	}

	withPreviewer(t)
	// 缺 api_key_id → 400。
	status, body = doRequest(t, srv, http.MethodPost, path, token, map[string]any{"request": map[string]any{}})
	assertStatus(t, status, http.StatusBadRequest, body)
	// 下游模型不存在 → 404。
	status, body = doRequest(t, srv, http.MethodPost, "/admin/service-models/999999/preview", token, payload)
	assertStatus(t, status, http.StatusNotFound, body)

	status, body = doRequest(t, srv, http.MethodPost, path, token, payload)
	assertStatus(t, status, http.StatusOK, body)
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if raw["service_model_id"] != float64(svc.ID) || raw["provider_model_id"] != float64(7) {
		t.Fatalf("preview = %s, want service_model_id=%d provider_model_id=7", body, svc.ID)
	}
	// 新契约没有 router_id / ai_model_id / fallback 这三个退役字段。 // renamed:asserts-absence
	for _, gone := range []string{"router_id", "ai_model_id", "fallback", "fallback_of"} { // renamed:asserts-absence
		if _, ok := raw[gone]; ok {
			t.Errorf("preview still exposes %q: %s", gone, body)
		}
	}
}

// ---------------------------------------------------------------------------
// 密钥绑定改下游维度
// ---------------------------------------------------------------------------

func TestKeyBindingsUseServiceModelIDs(t *testing.T) {
	withStrategies(t)
	srv, store, token := newAdminServer(t)
	ownerID := seedOwner(t, store)
	svcA := createServiceModelBody(t, srv, token, serviceModelBody("Bind-A"))
	svcB := createServiceModelBody(t, srv, token, serviceModelBody("Bind-B"))

	status, body := doRequest(t, srv, http.MethodPost, "/admin/keys", token, map[string]any{
		"name":     "svc-key",
		"user_id":  ownerID,
		"bindings": []map[string]any{{"service_model_id": svcA.ID}},
	})
	assertStatus(t, status, http.StatusCreated, body)
	created := mustDecode[keyResp](t, body)
	if len(created.Bindings) != 1 {
		t.Fatalf("bindings = %+v, want 1", created.Bindings)
	}
	if created.Bindings[0].ServiceModelID != svcA.ID || created.Bindings[0].Name != "Bind-A" {
		t.Fatalf("binding view = %+v, want downstream Bind-A", created.Bindings[0])
	}
	// 旧绑定维度字段一律不再出现。
	var rawKeys map[string]any
	if err := json.Unmarshal(body, &rawKeys); err != nil {
		t.Fatalf("decode key: %v", err)
	}
	bindingsRaw, _ := rawKeys["bindings"].([]any)
	if len(bindingsRaw) != 1 {
		t.Fatalf("bindings raw = %v", rawKeys["bindings"])
	}
	item, _ := bindingsRaw[0].(map[string]any)
	for _, gone := range []string{"ai_model_id", "role", "sort_order", "has_key"} { // renamed:asserts-absence
		if _, ok := item[gone]; ok {
			t.Errorf("binding item still exposes %q: %s", gone, body)
		}
	}

	// 整体替换。
	status, body = doRequest(t, srv, http.MethodPut, "/admin/keys/"+itoa(created.ID), token, map[string]any{
		"bindings": []map[string]any{{"service_model_id": svcB.ID}},
	})
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[keyResp](t, body).Bindings; len(got) != 1 || got[0].ServiceModelID != svcB.ID {
		t.Fatalf("bindings after replace = %+v, want Bind-B", got)
	}

	// 校验：未知下游模型、重复、0 与正 ID 混用都是 400，且不产生半更新。
	bad := [][]map[string]any{
		{{"service_model_id": 999999}},
		{{"service_model_id": svcA.ID}, {"service_model_id": svcA.ID}},
		{{"service_model_id": 0}, {"service_model_id": svcA.ID}},
	}
	for i, bindings := range bad {
		status, body := doRequest(t, srv, http.MethodPut, "/admin/keys/"+itoa(created.ID), token,
			map[string]any{"bindings": bindings})
		if status != http.StatusBadRequest {
			t.Errorf("case %d: status = %d, want 400 (body=%s)", i, status, body)
		}
	}
	status, body = doRequest(t, srv, http.MethodGet, "/admin/keys/"+itoa(created.ID), token, nil)
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[keyResp](t, body).Bindings; len(got) != 1 || got[0].ServiceModelID != svcB.ID {
		t.Fatalf("bindings changed by rejected updates: %+v", got)
	}
}

// 创建密钥时绑定失败不得留下孤儿密钥。
func TestKeyCreateBindingsAreAtomic(t *testing.T) {
	srv, store, token := newAdminServer(t)
	ownerID := seedOwner(t, store)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/keys", token, map[string]any{
		"name":     "orphan-key",
		"user_id":  ownerID,
		"bindings": []map[string]any{{"service_model_id": 424242}},
	})
	assertStatus(t, status, http.StatusBadRequest, body)

	status, body = doRequest(t, srv, http.MethodGet, "/admin/keys", token, nil)
	assertStatus(t, status, http.StatusOK, body)
	if list := mustDecode[keyListResp](t, body); len(list.Keys) != 0 {
		t.Fatalf("rejected create left %d key(s) behind: %+v", len(list.Keys), list.Keys)
	}
}

// 通配密钥的详情与列表视图必须一致地回显 service_model_id: 0 项。
func TestKeyBindingsAllModelsEcho(t *testing.T) {
	withStrategies(t)
	srv, store, token := newAdminServer(t)
	ownerID := seedOwner(t, store)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/keys", token, map[string]any{
		"name":     "all-models-key",
		"user_id":  ownerID,
		"bindings": []map[string]any{{"service_model_id": 0}},
	})
	assertStatus(t, status, http.StatusCreated, body)
	created := mustDecode[keyResp](t, body)
	assertAllModelsBindingView(t, created.Bindings)

	status, body = doRequest(t, srv, http.MethodGet, "/admin/keys/"+itoa(created.ID), token, nil)
	assertStatus(t, status, http.StatusOK, body)
	assertAllModelsBindingView(t, mustDecode[keyResp](t, body).Bindings)

	status, body = doRequest(t, srv, http.MethodGet, "/admin/keys", token, nil)
	assertStatus(t, status, http.StatusOK, body)
	list := mustDecode[keyListResp](t, body)
	if len(list.Keys) != 1 || list.Keys[0].ID != created.ID {
		t.Fatalf("key list = %+v, want only key %d", list.Keys, created.ID)
	}
	assertAllModelsBindingView(t, list.Keys[0].Bindings)
}

// assertAllModelsBindingView 断言绑定视图只含首位的通配哨兵项。
func assertAllModelsBindingView(t *testing.T, bindings []bindingResp) {
	t.Helper()
	if len(bindings) != 1 {
		t.Fatalf("bindings = %+v, want one all-models entry", bindings)
	}
	if b := bindings[0]; b.ServiceModelID != 0 || b.Name != "*" || !b.Enabled {
		t.Fatalf("all-models binding view = %+v, want service_model_id=0, name=*, enabled=true", b)
	}
}

// 0 与正 ID 混用在创建与整体替换两条路径都是 400，且不产生半更新。
func TestKeyBindingsAllModelsExclusiveRejected(t *testing.T) {
	withStrategies(t)
	srv, store, token := newAdminServer(t)
	ownerID := seedOwner(t, store)
	svc := createServiceModelBody(t, srv, token, serviceModelBody("Exclusive-Svc"))
	mixed := []map[string]any{{"service_model_id": 0}, {"service_model_id": svc.ID}}

	status, body := doRequest(t, srv, http.MethodPost, "/admin/keys", token, map[string]any{
		"name":     "mixed-key",
		"user_id":  ownerID,
		"bindings": mixed,
	})
	assertStatus(t, status, http.StatusBadRequest, body)
	assertExclusiveError(t, body)

	status, body = doRequest(t, srv, http.MethodGet, "/admin/keys", token, nil)
	assertStatus(t, status, http.StatusOK, body)
	if list := mustDecode[keyListResp](t, body); len(list.Keys) != 0 {
		t.Fatalf("rejected create left %d key(s) behind: %+v", len(list.Keys), list.Keys)
	}

	created := createKey(t, srv, token, ownerID, []map[string]any{{"service_model_id": svc.ID}})
	status, body = doRequest(t, srv, http.MethodGet, "/admin/keys/"+itoa(created.ID), token, nil)
	assertStatus(t, status, http.StatusOK, body)
	before := mustDecode[keyResp](t, body).Bindings
	if len(before) != 1 || before[0].ServiceModelID != svc.ID {
		t.Fatalf("bindings before rejected update = %+v, want only svc %d", before, svc.ID)
	}

	status, body = doRequest(t, srv, http.MethodPut, "/admin/keys/"+itoa(created.ID), token,
		map[string]any{"bindings": mixed})
	assertStatus(t, status, http.StatusBadRequest, body)
	assertExclusiveError(t, body)

	status, body = doRequest(t, srv, http.MethodGet, "/admin/keys/"+itoa(created.ID), token, nil)
	assertStatus(t, status, http.StatusOK, body)
	after := mustDecode[keyResp](t, body).Bindings
	if len(after) != len(before) || after[0] != before[0] {
		t.Fatalf("bindings changed by rejected update: got %+v, want %+v", after, before)
	}
}

// assertExclusiveError 断言 400 文案说明 0 必须独占。
func assertExclusiveError(t *testing.T, body []byte) {
	t.Helper()
	if msg := decodeError(t, body).Error.Message; !strings.Contains(msg, "service_model_id 0 must be exclusive") {
		t.Fatalf("error message = %q, want exclusive notice, body: %s", msg, body)
	}
}

// ---------------------------------------------------------------------------
// 删除引用检查与级联
// ---------------------------------------------------------------------------

// 上游模型被关联边引用时删除必须 409，解除引用后才能删。
func TestDeleteProviderModelCascadesEmptyAutoServiceModel(t *testing.T) {
	withStrategies(t)
	srv, store, token := newAdminServer(t)
	up := createModel(t, srv, token, "cascade-up", model.ModelTypeOpenAI)
	svc, err := store.GetServiceModelByNameKey(context.Background(),
		model.NormalizeServiceModelName("mock/cascade-up"))
	if err != nil {
		t.Fatalf("auto service model not created: %v", err)
	}
	status, body := doRequest(t, srv, http.MethodGet, "/admin/service-models/"+itoa(svc.ID), token, nil)
	assertStatus(t, status, http.StatusOK, body)

	status, body = doRequest(t, srv, http.MethodDelete, "/admin/provider-models/"+itoa(up), token, nil)
	assertStatus(t, status, http.StatusOK, body)
	status, body = doRequest(t, srv, http.MethodGet, "/admin/service-models/"+itoa(svc.ID), token, nil)
	assertStatus(t, status, http.StatusNotFound, body)
}

func TestDeleteProviderModelRejectedWhenReferenced(t *testing.T) {
	withStrategies(t)
	srv, _, token := newAdminServer(t)
	svc := createServiceModelBody(t, srv, token, serviceModelBody("Ref-Svc"))
	up := createModel(t, srv, token, "up-ref", model.ModelTypeOpenAI)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/service-models/"+itoa(svc.ID)+"/targets", token,
		map[string]any{"provider_model_id": up})
	assertStatus(t, status, http.StatusCreated, body)

	status, body = doRequest(t, srv, http.MethodDelete, "/admin/provider-models/"+itoa(up), token, nil)
	if status != http.StatusConflict {
		t.Fatalf("delete referenced provider model = %d, want 409 (body=%s)", status, body)
	}
	if msg := decodeError(t, body).Error.Message; !strings.Contains(msg, "reference") {
		t.Errorf("409 message should mention references, got %q", msg)
	}
	// 被拒后模型仍在。
	status, body = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(up), token, nil)
	assertStatus(t, status, http.StatusOK, body)

	// 解除引用后可删。
	status, body = doRequest(t, srv, http.MethodGet, "/admin/service-models/"+itoa(svc.ID)+"/targets", token, nil)
	assertStatus(t, status, http.StatusOK, body)
	targets := mustDecode[serviceModelTargetsResp](t, body).Targets
	status, body = doRequest(t, srv, http.MethodDelete,
		"/admin/service-models/"+itoa(svc.ID)+"/targets/"+itoa(targets[0].ID), token, nil)
	if status != http.StatusNoContent {
		t.Fatalf("delete target = %d (body=%s)", status, body)
	}
	status, body = doRequest(t, srv, http.MethodDelete, "/admin/provider-models/"+itoa(up), token, nil)
	assertStatus(t, status, http.StatusOK, body)
	status, body = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(up), token, nil)
	assertStatus(t, status, http.StatusNotFound, body)
}

// 删下游模型时同事务级联清关联边、密钥绑定与 scope=model 的护栏绑定。
func TestDeleteServiceModelCascades(t *testing.T) {
	withStrategies(t)
	srv, store, token := newAdminServer(t)
	svc := createServiceModelBody(t, srv, token, serviceModelBody("Cascade-Svc"))
	up := createModel(t, srv, token, "up-cascade", model.ModelTypeOpenAI)
	ownerID := seedOwner(t, store)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/service-models/"+itoa(svc.ID)+"/targets", token,
		map[string]any{"provider_model_id": up})
	assertStatus(t, status, http.StatusCreated, body)

	key := createKey(t, srv, token, ownerID, []map[string]any{{"service_model_id": svc.ID}})

	// 护栏绑定：scope=model 的 target_id 指下游模型 ID（裁决 37）。
	guardrail := createGuardrail(t, srv, token, keywordBody("cascade-guard"))
	status, body = doRequest(t, srv, http.MethodPut, "/admin/guardrails/"+itoa(guardrail.ID)+"/bindings", token,
		map[string]any{"bindings": []map[string]any{
			{"scope": "site", "target_id": 0},
			{"scope": "model", "target_id": svc.ID},
		}})
	assertStatus(t, status, http.StatusOK, body)

	status, body = doRequest(t, srv, http.MethodDelete, "/admin/service-models/"+itoa(svc.ID), token, nil)
	if status != http.StatusNoContent {
		t.Fatalf("delete service model = %d, want 204 (body=%s)", status, body)
	}

	// 关联边清空。
	rows, err := store.ListAIModelTargets(context.Background(), svc.ID)
	if err != nil {
		t.Fatalf("list targets: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("targets not cleaned: %+v", rows)
	}
	// 密钥绑定清空。
	//
	// 刻意**不**经 GET /admin/keys 断言：该视图 inner-JOIN ai_model（down 行），
	// 而此刻下游名已被删除，JOIN 必然 0 行——即使级联 DELETE 整条被删掉，断言也照样通过
	// （空断言）。ListServiceModelIDsByOwner 只 JOIN api_keys，能真实反映绑定表内容。
	boundIDs, err := store.ListServiceModelIDsByOwner(context.Background(), ownerID)
	if err != nil {
		t.Fatalf("list service model ids by owner: %v", err)
	}
	for _, id := range boundIDs {
		if id == svc.ID {
			t.Errorf("api_key binding rows still reference the deleted service model %d: %v", svc.ID, boundIDs)
		}
	}
	// 再用 HTTP 视图确认密钥行本身还在（只是没有可见模型）。
	status, body = doRequest(t, srv, http.MethodGet, "/admin/keys/"+itoa(key.ID), token, nil)
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[keyResp](t, body).Bindings; len(got) != 0 {
		t.Errorf("key service model bindings not cleaned: %+v", got)
	}
	// 护栏 scope=model 绑定清空，site 绑定保留。
	status, body = doRequest(t, srv, http.MethodGet, "/admin/guardrails/"+itoa(guardrail.ID)+"/bindings", token, nil)
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[guardrailBindingsResp](t, body).Bindings; len(got) != 1 || got[0].Scope != "site" {
		t.Errorf("guardrail bindings after service model delete = %+v, want only site", got)
	}
}

// TestDeleteServiceModelReferencedByTarget 覆盖管理面 409：downB 是 downA 的候选目标时
// 删除 downB 被拒（引用保护），detach 边后可删。
func TestDeleteServiceModelReferencedByTarget(t *testing.T) {
	withStrategies(t)
	srv, _, token := newAdminServer(t)
	downB := createServiceModelBody(t, srv, token, serviceModelBody("Referenced-Down-B"))
	downA := createServiceModelBody(t, srv, token, serviceModelBody("Referencing-Down-A"))

	status, body := doRequest(t, srv, http.MethodPost, "/admin/service-models/"+itoa(downA.ID)+"/targets", token,
		map[string]any{"provider_model_id": downB.ID})
	assertStatus(t, status, http.StatusCreated, body)

	status, body = doRequest(t, srv, http.MethodDelete, "/admin/service-models/"+itoa(downB.ID), token, nil)
	if status != http.StatusConflict {
		t.Fatalf("delete referenced service model = %d, want 409 (body=%s)", status, body)
	}
	if !strings.Contains(string(body), "target of 1 service model") {
		t.Fatalf("409 body = %s, want a reference-protection message", body)
	}
	// 行未被删除。
	status, body = doRequest(t, srv, http.MethodGet, "/admin/service-models/"+itoa(downB.ID), token, nil)
	assertStatus(t, status, http.StatusOK, body)

	// detach 引用边后删除成功。
	status, body = doRequest(t, srv, http.MethodGet, "/admin/service-models/"+itoa(downA.ID)+"/targets", token, nil)
	assertStatus(t, status, http.StatusOK, body)
	list := mustDecode[struct {
		Targets []struct {
			ID uint `json:"id"`
		} `json:"targets"`
	}](t, body)
	if len(list.Targets) != 1 {
		t.Fatalf("doing targets = %+v, want 1", list.Targets)
	}
	status, body = doRequest(t, srv, http.MethodDelete,
		"/admin/service-models/"+itoa(downA.ID)+"/targets/"+itoa(list.Targets[0].ID), token, nil)
	assertStatus(t, status, http.StatusNoContent, body)
	status, body = doRequest(t, srv, http.MethodDelete, "/admin/service-models/"+itoa(downB.ID), token, nil)
	assertStatus(t, status, http.StatusNoContent, body)
}

// 上游模型删除与下游模型删除互不干扰：删除上游不清理 scope=model 的下游护栏绑定。
func TestDeleteProviderModelKeepsDownstreamGuardrailBindings(t *testing.T) {
	withStrategies(t)
	srv, _, token := newAdminServer(t)
	// 先建上游再建下游，使两者 ID 空间上有交集风险（上游 ID 更小）。
	up := createModel(t, srv, token, "up-keep", model.ModelTypeOpenAI)
	for i := 0; i < 3; i++ {
		createModel(t, srv, token, "up-filler-"+itoa(uint(i)), model.ModelTypeOpenAI)
	}
	guardrail := createGuardrail(t, srv, token, keywordBody("keep-guard"))
	// 直接经管理面建下游（ID 可能与 upstream 相同或不同，正是要钉住「按 ID 跨域误删」）。
	svc := createServiceModelBody(t, srv, token, serviceModelBody("Keep-Svc"))
	status, body := doRequest(t, srv, http.MethodPut, "/admin/guardrails/"+itoa(guardrail.ID)+"/bindings", token,
		map[string]any{"bindings": []map[string]any{{"scope": "model", "target_id": svc.ID}}})
	assertStatus(t, status, http.StatusOK, body)

	status, body = doRequest(t, srv, http.MethodDelete, "/admin/provider-models/"+itoa(up), token, nil)
	assertStatus(t, status, http.StatusOK, body)

	status, body = doRequest(t, srv, http.MethodGet, "/admin/guardrails/"+itoa(guardrail.ID)+"/bindings", token, nil)
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[guardrailBindingsResp](t, body).Bindings; len(got) != 1 || got[0].TargetID != svc.ID {
		t.Errorf("downstream guardrail binding damaged by provider model delete: %+v", got)
	}
}

// 被 MCP 服务器引用的凭据删除必须 409（CountCredentialRefs 已含 MCP 计数，不得绕过）。
func TestDeleteCredentialRejectedByMCPServer(t *testing.T) {
	srv, store, _, token := credServer(t)
	cred := createCredential(t, srv, token, "mcp-cred", []map[string]any{
		headerSecret("Authorization", "Bearer mcp"),
	}, nil)

	if err := store.CreateMCPServer(context.Background(), &model.MCPServer{
		Name:         "mcprefref",
		Transport:    "http",
		URL:          "https://mcp.example.com",
		AuthMode:     "credential",
		CredentialID: cred.ID,
		Enabled:      true,
	}); err != nil {
		t.Fatalf("create mcp server: %v", err)
	}

	status, body := doRequest(t, srv, http.MethodDelete, "/admin/credentials/"+itoa(cred.ID), token, nil)
	if status != http.StatusConflict {
		t.Fatalf("delete credential referenced by mcp server = %d, want 409 (body=%s)", status, body)
	}
	if msg := decodeError(t, body).Error.Message; !strings.Contains(msg, "mcp") {
		t.Errorf("409 message should mention the mcp server reference, got %q", msg)
	}
}

// 下游模型删除清理关联边（实体删除的级联口径）。
func TestTargetsCleanedOnEntityDelete(t *testing.T) {
	withStrategies(t)
	srv, store, token := newAdminServer(t)
	svc := createServiceModelBody(t, srv, token, serviceModelBody("Clean-Svc"))
	up := createModel(t, srv, token, "up-clean", model.ModelTypeOpenAI)
	ownerID := seedOwner(t, store)
	key := createKey(t, srv, token, ownerID, nil)

	for _, payload := range []map[string]any{
		{"provider_model_id": up},
		{"provider_model_id": up, "scope": "key", "scope_id": key.ID, "priority": 1},
	} {
		status, body := doRequest(t, srv, http.MethodPost, "/admin/service-models/"+itoa(svc.ID)+"/targets",
			token, payload)
		assertStatus(t, status, http.StatusCreated, body)
	}
	if rows, err := store.ListAIModelTargets(context.Background(), svc.ID); err != nil || len(rows) != 2 {
		t.Fatalf("seed targets = %d, err %v", len(rows), err)
	}

	status, body := doRequest(t, srv, http.MethodDelete, "/admin/service-models/"+itoa(svc.ID), token, nil)
	if status != http.StatusNoContent {
		t.Fatalf("delete = %d (body=%s)", status, body)
	}
	if rows, err := store.ListAIModelTargets(context.Background(), svc.ID); err != nil || len(rows) != 0 {
		t.Fatalf("targets after delete = %d, err %v, want 0", len(rows), err)
	}
}

// ---------------------------------------------------------------------------
// discover 保留临时明文 api_key 入参
// ---------------------------------------------------------------------------

func TestCredentialsDiscoverKeepsTransientAPIKey(t *testing.T) {
	allowPrivateUpstreamsForTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-transient" {
			t.Errorf("authorization = %q, want the transient plaintext key", got)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-transient"}]}`))
	}))
	t.Cleanup(upstream.Close)

	srv, _, token := newAdminServer(t)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models/discover", token, map[string]any{
		"model_type": "openai-completions",
		"url":        upstream.URL + "/v1",
		"api_key":    "sk-transient",
	})
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[discoverResp](t, body)
	if !got.OK || len(got.Models) != 1 || got.Models[0] != "gpt-transient" {
		t.Fatalf("discover = %+v, want the upstream model list", got)
	}
}

// TestServiceModelResponseHasKindDown 断言 /admin/service-models 的模型响应带 kind:"down"，
// 且协议值为空串（protocol_type 只对 up 行有意义）。
func TestServiceModelResponseHasKindDown(t *testing.T) {
	withStrategies(t)
	srv, _, adminToken := newAdminServer(t)
	svc := createServiceModel(t, srv, adminToken, "kind-down")

	status, body := doRequest(t, srv, http.MethodGet, "/admin/service-models/"+itoa(svc.ID), adminToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	got := mustDecode[serviceModelResp](t, body)
	if got.Kind != "down" {
		t.Errorf("kind = %q, want down", got.Kind)
	}
	if got.ProtocolType != "" {
		t.Errorf("service model response protocol_type = %q, want empty for down rows", got.ProtocolType)
	}

	status, body = doRequest(t, srv, http.MethodGet, "/admin/service-models", adminToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	list := mustDecode[serviceModelListResp](t, body)
	if len(list.ServiceModels) != 1 || list.ServiceModels[0].Kind != "down" {
		t.Errorf("service model list = %+v, want one item with kind down", list.ServiceModels)
	}
	if len(list.ServiceModels) == 1 && list.ServiceModels[0].ProtocolType != "" {
		t.Errorf("service model list protocol_type = %q, want empty for down rows",
			list.ServiceModels[0].ProtocolType)
	}
}

// TestKindMismatchIsNotFound 断言跨视图访问种类不符的行按 404 处理，而不是 500：
// up 行不在 /admin/service-models 视图里，down 行不在 /admin/provider-models 视图里。
func TestKindMismatchIsNotFound(t *testing.T) {
	withStrategies(t)
	srv, _, token := newAdminServer(t)
	upID := createModel(t, srv, token, "kind-mismatch-up", model.ModelTypeOpenAI)
	svc := createServiceModel(t, srv, token, "kind-mismatch-down")

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/admin/service-models/" + itoa(upID)},
		{http.MethodPut, "/admin/service-models/" + itoa(upID)},
		{http.MethodDelete, "/admin/service-models/" + itoa(upID)},
		{http.MethodGet, "/admin/service-models/" + itoa(upID) + "/targets"},
		{http.MethodPost, "/admin/service-models/" + itoa(upID) + "/targets"},
		{http.MethodGet, "/admin/provider-models/" + itoa(svc.ID)},
		{http.MethodPut, "/admin/provider-models/" + itoa(svc.ID)},
		{http.MethodDelete, "/admin/provider-models/" + itoa(svc.ID)},
		{http.MethodPost, "/admin/provider-models/" + itoa(svc.ID) + "/connectivity"},
	} {
		status, body := doRequest(t, srv, tc.method, tc.path, token, map[string]any{})
		if status != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404 (body=%s)", tc.method, tc.path, status, body)
		}
	}
}
