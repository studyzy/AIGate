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

// 本文件覆盖决策模型在管理面的契约：新 model_type 的校验、billing_mode 的默认与校验、
// 跨族修改 model_type 的守卫，以及决策模型的连通性探测口径。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"aigate/internal/model"
	"aigate/internal/provider"
)

// decisionProbeUpstream 是一个回答 noul 问句的 mock 决策上游。
type decisionProbeUpstream struct {
	mu    sync.Mutex
	path  string
	calls int
}

func startDecisionProbeUpstream(t *testing.T) (*httptest.Server, *decisionProbeUpstream) {
	t.Helper()
	rec := &decisionProbeUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.path = r.URL.Path
		rec.calls++
		rec.mu.Unlock()
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w,
			`{"model":"jev-1.14.0","answers":{"reachable":{"type":"noul","noul":0.97}},`+
				`"usage":{"input_tokens":20,"output_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func TestCreateModel_DecisionTypeDefaultsInputOnly(t *testing.T) {
	srv, _, token := newAdminServer(t)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models", token, map[string]any{
		"provider": "typesafe", "model_id": "jev-latest", "model_name": "Jev",
		"url": "https://api.typesafe.ai/v1", "api_key": "ts-key", "model_type": "systemone",
	})
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("create: status=%d body=%s", status, body)
	}
	var created struct {
		ModelType   string `json:"protocol_type"`
		BillingMode string `json:"billing_mode"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.ModelType != "systemone" || created.BillingMode != model.BillingModeInputOnly {
		t.Fatalf("created = %+v", created)
	}
}

func TestCreateModel_ChatTypeDefaultsPerToken(t *testing.T) {
	srv, _, token := newAdminServer(t)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models", token, map[string]any{
		"model_id": "gpt-x", "url": "https://api.example.com/v1", "api_key": "k",
		"model_type": "openai-completions",
	})
	if status != http.StatusOK && status != http.StatusCreated {
		t.Fatalf("create: status=%d body=%s", status, body)
	}
	var created struct {
		BillingMode string `json:"billing_mode"`
	}
	_ = json.Unmarshal(body, &created)
	if created.BillingMode != model.BillingModePerToken {
		t.Fatalf("billing_mode = %q", created.BillingMode)
	}
}

func TestCreateModel_InvalidBillingMode(t *testing.T) {
	srv, _, token := newAdminServer(t)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models", token, map[string]any{
		"model_id": "m", "url": "https://api.example.com/v1", "api_key": "k",
		"model_type": "systemone", "billing_mode": "tokens",
	})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", status, body)
	}
	if !strings.Contains(string(body), "billing_mode") {
		t.Fatalf("body = %s", body)
	}
}

func TestCreateModel_AliasTypeRejected(t *testing.T) {
	srv, _, token := newAdminServer(t)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models", token, map[string]any{
		"model_id": "m", "url": "https://api.example.com/v1", "api_key": "k",
		"model_type": "openai-decisions-alias",
	})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", status, body)
	}
	if !strings.Contains(string(body), "openai-decisions") || !strings.Contains(string(body), "systemone") {
		t.Fatalf("error must list the decision types: %s", body)
	}
}

// 上游模型被下游名关联时禁止跨族改 model_type；解除关联后放行。
//
// 夹具刻意全部走**生产写路径**（管理面建上游 → 建下游名 → 建关联边）：
// 早前用它手写旧绑定表的绑定行，恰好让「按密钥绑定数判断」的错误判据通过，
// 掩盖了该守卫在生产上恒为 0 的事实。
func TestUpdateModel_CrossFamilyRejectedWhenReferenced(t *testing.T) {
	withStrategies(t)
	srv, store, token := newAdminServer(t)

	upstreamID := createModel(t, srv, token, "jev-crossfamily", model.ModelTypeSystemOne)
	svc := createServiceModel(t, srv, token, "Cross-Family", upstreamID)
	autoSvc, err := store.GetServiceModelByNameKey(context.Background(), "mock-jev-crossfamily")
	if err != nil {
		t.Fatalf("get auto service model: %v", err)
	}

	status, body := doRequest(t, srv, http.MethodPut, "/admin/provider-models/"+itoa(upstreamID), token,
		map[string]any{"model_type": "openai-completions"})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s, want 400 (upstream is a target of a service model)", status, body)
	}
	if !strings.Contains(string(body), "detach") {
		t.Fatalf("error should tell the admin to detach the target, got %s", body)
	}
	// 被拒后 model_type 未变。
	status, body = doRequest(t, srv, http.MethodGet, "/admin/provider-models/"+itoa(upstreamID), token, nil)
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[modelResp](t, body); got.ModelType != model.ModelTypeSystemOne {
		t.Fatalf("model_type changed by the rejected update: %q", got.ModelType)
	}

	// 解除关联（删边）后放行。生产写路径创建上游时会同时自动生成路由实例与自动候选边，
	// 手工边解除后还需删除自动实例（连同其自动边）才能解除引用。
	status, body = doRequest(t, srv, http.MethodGet,
		"/admin/service-models/"+itoa(svc.ID)+"/targets", token, nil)
	assertStatus(t, status, http.StatusOK, body)
	targets := mustDecode[serviceModelTargetsResp](t, body).Targets
	if len(targets) != 1 {
		t.Fatalf("targets = %+v, want 1", targets)
	}
	status, body = doRequest(t, srv, http.MethodDelete,
		"/admin/service-models/"+itoa(svc.ID)+"/targets/"+itoa(targets[0].ID), token, nil)
	if status != http.StatusNoContent {
		t.Fatalf("delete target = %d body=%s", status, body)
	}
	status, body = doRequest(t, srv, http.MethodDelete,
		"/admin/service-models/"+itoa(autoSvc.ID), token, nil)
	assertStatus(t, status, http.StatusNoContent, body)

	status, body = doRequest(t, srv, http.MethodPut, "/admin/provider-models/"+itoa(upstreamID), token,
		map[string]any{"model_type": "openai-completions"})
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[modelResp](t, body); got.ModelType != model.ModelTypeOpenAI {
		t.Fatalf("model_type after detach = %q, want openai-completions", got.ModelType)
	}
}

// 自动候选边（auto_created=true）不阻塞跨族改 model_type；只有管理员手工建立的候选边才阻塞。
func TestUpdateModel_CrossFamilyAllowedWhenOnlyAutoEdgeExists(t *testing.T) {
	withStrategies(t)
	srv, store, token := newAdminServer(t)

	upstreamID := createModel(t, srv, token, "jev-auto-only", model.ModelTypeOpenAI)
	autoSvc, err := store.GetServiceModelByNameKey(context.Background(), "mock-jev-auto-only")
	if err != nil || autoSvc.AutoKey == nil {
		t.Fatalf("auto service model = %+v err=%v, want auto_key", autoSvc, err)
	}

	// 无手工边：自动边不阻塞。
	status, body := doRequest(t, srv, http.MethodPut, "/admin/provider-models/"+itoa(upstreamID), token,
		map[string]any{"model_type": "systemone"})
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[modelResp](t, body); got.ModelType != model.ModelTypeSystemOne {
		t.Fatalf("model_type = %q, want systemone", got.ModelType)
	}

	// 加一条手工候选边后阻塞。
	manualSvc := createServiceModel(t, srv, token, "Manual-Auto-Family", upstreamID)
	status, body = doRequest(t, srv, http.MethodPut, "/admin/provider-models/"+itoa(upstreamID), token,
		map[string]any{"model_type": "openai-completions"})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s, want 400 (manual edge blocks family change)", status, body)
	}
	if !strings.Contains(string(body), "detach") {
		t.Fatalf("error should tell the admin to detach the target, got %s", body)
	}

	// 删除手工边（删除手工服务模型级联清理边）后放行；自动边始终在。
	status, body = doRequest(t, srv, http.MethodDelete, "/admin/service-models/"+itoa(manualSvc.ID), token, nil)
	assertStatus(t, status, http.StatusNoContent, body)
	status, body = doRequest(t, srv, http.MethodPut, "/admin/provider-models/"+itoa(upstreamID), token,
		map[string]any{"model_type": "openai-completions"})
	assertStatus(t, status, http.StatusOK, body)
}

// 决策模型的探测发一道 noul 问句，回执是形式如 yes=0.97 的概率。
func TestConnectivity_DecisionModel(t *testing.T) {
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })
	upstream, rec := startDecisionProbeUpstream(t)
	srv, store, token := newAdminServer(t)
	ctx := context.Background()

	m := &model.AIModel{Provider: "typesafe", ModelID: "jev-latest", ModelName: "Jev",
		URL: upstream.URL + "/v1", ProtocolType: model.ModelTypeSystemOne,
		BillingMode: model.BillingModeInputOnly, QuotaDay: -1, Enabled: true}
	if err := store.CreateProviderModel(ctx, m); err != nil {
		t.Fatalf("create model: %v", err)
	}

	status, body := doRequest(t, srv, http.MethodPost, "/admin/provider-models/"+itoa(m.ID)+"/connectivity", token, nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, body)
	}
	var probe struct {
		OK    bool   `json:"ok"`
		Reply string `json:"reply"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !probe.OK || probe.Reply != "yes=0.97" {
		t.Fatalf("probe = %+v", probe)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.path != "/v1/systemone" {
		t.Fatalf("upstream path = %q", rec.path)
	}
}
