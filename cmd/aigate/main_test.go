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

// Package main 白盒测试单二进制入口的路由装配：入口包不可被外部导入，故只能同包驱动装配函数。
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"aigate/internal/billing"
	"aigate/internal/config"
	"aigate/internal/guardrail"
	"aigate/internal/model"
	"aigate/internal/proxy"
)

// newDeploymentMux 复刻 run() 的装配顺序：先注册数据面，再按站点开关装配 MCP 与管理面，
// 最后挂上根路径兜底；返回真实 mux 供 httptest 逐路径断言。
func newDeploymentMux(t *testing.T, enabled bool) *http.ServeMux {
	t.Helper()

	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "deploy.db"))
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		_ = store.Close()
		t.Fatalf("migrate test db: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	src := billing.NewStoreSource(store)
	mux := http.NewServeMux()
	usage := proxy.NewUsageWriter(store, 16, billing.NewEngine(src, time.UTC))
	proxy.NewHandler(store, usage, 429).Register(mux)

	cfg := &config.Config{MCPEnabled: enabled, MCPCallRetentionDays: 30}
	gw, err := registerMCPGateway(context.Background(), mux, store, src, nil, cfg, nil)
	if err != nil {
		t.Fatalf("registerMCPGateway(enabled=%v): %v", enabled, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := gw.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	// 与 run() 一致：未匹配路径保持 404。
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	return mux
}

// deploymentRequest 走真实 mux 发一次请求（不经网络，仅用 httptest 录制响应）。
func deploymentRequest(t *testing.T, mux *http.ServeMux, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

// TestDisabledDeploymentNoMCPRoutes 核对默认关闭时不新增任何 MCP 路由，数据面鉴权行为不变。
func TestDisabledDeploymentNoMCPRoutes(t *testing.T) {
	mux := newDeploymentMux(t, false)

	for _, tc := range []struct {
		method, target string
	}{
		{"GET", "/mcp"},
		{"POST", "/mcp"},
		{"DELETE", "/mcp"},
		{"GET", "/mcp/enabled"},
		{"GET", "/mcp/sse"},
		{"POST", "/mcp/sse"},
		{"GET", "/mcp/alpha"},
	} {
		rec := deploymentRequest(t, mux, tc.method, tc.target)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", tc.method, tc.target, rec.Code)
		}
	}

	// 既有 LLM 数据面：无 sk- 密钥仍按原口径 401。
	rec := deploymentRequest(t, mux, "POST", "/v1/chat/completions")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /v1/chat/completions = %d, want 401", rec.Code)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if _, ok := body["error"]; !ok {
		t.Errorf("POST /v1/chat/completions body = %s, want {\"error\":{...}}", rec.Body.String())
	}
}

// TestEnabledDeploymentRegistersRoutes 核对启用后下游路由确实挂上，且 /mcp/enabled 只回布尔开关。
func TestEnabledDeploymentRegistersRoutes(t *testing.T) {
	mux := newDeploymentMux(t, true)

	rec := deploymentRequest(t, mux, "GET", "/mcp/enabled")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /mcp/enabled = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /mcp/enabled: %v", err)
	}
	if len(body) != 1 || body["enabled"] != true {
		t.Errorf("GET /mcp/enabled body = %s, want only {\"enabled\":true}", rec.Body.String())
	}

	// 路由已注册：无凭据打到 MCP handler 走 401，而不是 404。
	rec = deploymentRequest(t, mux, "POST", "/mcp")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("POST /mcp = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
}

// TestGuardrailKindsWired 钉死生产装配：四类内置护栏必须经 main 的空导入注册，
// 否则 /admin/guardrails/kinds 缺项、快照加载时 Open 返回 unknown kind。
func TestGuardrailKindsWired(t *testing.T) {
	for _, name := range []string{"keyword", "llm_judge", "decision_model", "http"} {
		k, err := guardrail.Open(name, &guardrail.Deps{})
		if err != nil {
			t.Errorf("Open(%q) = %v, want registered kind", name, err)
			continue
		}
		if k.Name() != name {
			t.Errorf("Open(%q).Name() = %q", name, k.Name())
		}
	}
}

// mainLoggingProbe 记录 logging_only 异步扫描实际跑过的次数。
type mainLoggingProbe struct{ calls atomic.Int64 }

func (*mainLoggingProbe) Name() string                   { return "main-test-logging-probe" }
func (*mainLoggingProbe) Validate(json.RawMessage) error { return nil }
func (*mainLoggingProbe) SupportsMask() bool             { return false }
func (p *mainLoggingProbe) Evaluate(context.Context, *guardrail.EvalInput, json.RawMessage) (*guardrail.Verdict, error) {
	p.calls.Add(1)
	return &guardrail.Verdict{Action: guardrail.ActionAllow}, nil
}

// TestStopGuardrailDrainsLoggingDispatcher 证明停机序列会先排空 logging_only 队列，
// 尾部审计不会因为只调用 eng.Stop 而静默丢失。
func TestStopGuardrailDrainsLoggingDispatcher(t *testing.T) {
	ctx := context.Background()
	store, err := model.Open(model.DBTypeSQLite, filepath.Join(t.TempDir(), "shutdown.db"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	if err := store.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	probe := &mainLoggingProbe{}
	guardrail.Register(probe.Name(), func(*guardrail.Deps) guardrail.Kind { return probe })
	g := &model.Guardrail{
		Name: "shutdown-probe", Kind: probe.Name(), Enabled: true,
		EventHooks: `["logging_only"]`, Action: "block", FailureMode: "fail_closed",
		StreamMode: "observe", TimeoutMS: 5000, Config: `{}`,
	}
	if err := store.CreateGuardrail(ctx, g); err != nil {
		t.Fatalf("create guardrail: %v", err)
	}
	if err := store.ReplaceGuardrailBindings(ctx, g.ID, []model.GuardrailBinding{
		{Scope: model.GuardrailScopeSite, Enabled: true},
	}); err != nil {
		t.Fatalf("bind guardrail: %v", err)
	}
	eng := guardrail.NewEngine(store)
	if err := eng.Reload(ctx); err != nil {
		t.Fatalf("reload engine: %v", err)
	}

	d := eng.LoggingDispatcher()
	const jobs = 3
	for i := 0; i < jobs; i++ {
		d.SubmitRequest(guardrail.RequestSnapshot{Texts: []string{"tail-audit"}},
			guardrail.Meta{RequestID: "req-shutdown", Route: "chat.completions"})
	}
	stopGuardrail(ctx, eng)

	if got := probe.calls.Load(); got != jobs {
		t.Errorf("logging_only scans = %d, want %d (dispatcher must be drained)", got, jobs)
	}
	if got := d.Dropped(); got != 0 {
		t.Errorf("dropped = %d, want 0 (no tail audit may be lost)", got)
	}
	// Stop 关过队列：之后的投递只增丢弃计数，不 panic、不阻塞。
	d.SubmitResponse(guardrail.ResponseSnapshot{Texts: []string{"late"}}, guardrail.Meta{})
	if got := d.Dropped(); got != 1 {
		t.Errorf("dropped after Stop = %d, want 1 (queue must be closed)", got)
	}
}
