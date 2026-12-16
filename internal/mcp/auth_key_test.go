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

// 下游 sk- 鉴权与密钥级范围求值的白盒测试：直接调用未导出的 authKeyMCP。
package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aigate/internal/event"
	"aigate/internal/httpx"
	"aigate/internal/model"
	"aigate/internal/requestlog"
)

// newAuthTestGateway 起一套隔离夹具：临时 SQLite、三台已启用服务器、已重载注册表。
func newAuthTestGateway(t *testing.T) (*Gateway, *model.Store, map[string]uint) {
	t.Helper()
	store := newUpstreamTestStore(t)
	ids := map[string]uint{}
	for _, name := range []string{"alpha", "beta", "gamma"} {
		srv := &model.MCPServer{
			Name: name, Transport: "http", URL: "https://mcp.example.test/mcp",
			AuthMode: "none", CustomHeaders: "{}", ToolAllowlist: "[]", ToolDenylist: "[]",
			TimeoutSeconds: 60, Enabled: true,
		}
		if err := store.CreateMCPServer(context.Background(), srv); err != nil {
			t.Fatalf("create MCP server %q: %v", name, err)
		}
		ids[name] = srv.ID
	}
	g := NewGateway(store)
	if err := g.ReloadRegistry(context.Background()); err != nil {
		t.Fatalf("ReloadRegistry: %v", err)
	}
	return g, store, ids
}

// mustCreateAuthKey 入库一把带明文 token 哈希的密钥并返回实体。
func mustCreateAuthKey(t *testing.T, store *model.Store, name, token string, expiresAt *time.Time) *model.APIKey {
	t.Helper()
	key := &model.APIKey{
		Name: name, UserID: 7, GroupID: 3,
		ProxyTokenHash: model.HashToken(token), ProxyTokenPrefix: token[:min(6, len(token))],
		Enabled: true, ExpiresAt: expiresAt,
	}
	if err := store.CreateAPIKeyWithServiceModels(context.Background(), key, nil); err != nil {
		t.Fatalf("CreateAPIKey(%q): %v", name, err)
	}
	return key
}

// mustGrantAuthServers 整体替换密钥的服务器授权。
func mustGrantAuthServers(t *testing.T, store *model.Store, keyID uint, ids ...uint) {
	t.Helper()
	grants := make([]model.APIKeyMCPServer, 0, len(ids))
	for _, id := range ids {
		grants = append(grants, model.APIKeyMCPServer{MCPServerID: id, AllowedTools: "[]"})
	}
	if err := store.ReplaceKeyMCPServers(context.Background(), keyID, grants); err != nil {
		t.Fatalf("ReplaceKeyMCPServers(%d): %v", keyID, err)
	}
}

// authTestRequest 构造一次 MCP HTTP 请求；name 非空时模拟 /mcp/{name} 的 PathValue。
func authTestRequest(method, target, name string, headers map[string]string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	if name != "" {
		r.SetPathValue("name", name)
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

// assertMCPErrorBody 断言统一错误体 {"error":{"message","type","code"}} 与状态码。
func assertMCPErrorBody(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%s)", rec.Code, wantStatus, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode error body: %v (body=%s)", err, rec.Body.String())
	}
	detail, ok := raw["error"]
	if !ok || len(detail) == 0 || detail[0] != '{' {
		t.Fatalf("错误体必须含 error 对象，实得 %s", rec.Body.String())
	}
	var body httpx.ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode httpx.ErrorBody: %v", err)
	}
	if body.Error.Message == "" || body.Error.Type != "error" || body.Error.Code != wantStatus {
		t.Fatalf("错误体字段不符: %+v", body)
	}
}

// authScopeNames 返回范围内服务器名字，按注册表授权顺序（ID 升序）。
func authScopeNames(scope *Scope) []string {
	out := make([]string, 0, len(scope.Servers))
	for _, srv := range scope.Servers {
		out = append(out, srv.Name)
	}
	return out
}

// TestAuthKeyMCPHeaders 覆盖 x-api-key 优先、Bearer 回落，以及缺失/无效/停用/过期密钥的 401 错误体。
func TestAuthKeyMCPHeaders(t *testing.T) {
	g, store, ids := newAuthTestGateway(t)
	good := mustCreateAuthKey(t, store, "good", "sk-good", nil)
	disabled := mustCreateAuthKey(t, store, "disabled", "sk-disabled", nil)
	expired := time.Now().Add(-time.Hour).UTC()
	expiredKey := mustCreateAuthKey(t, store, "expired", "sk-expired", &expired)
	mustGrantAuthServers(t, store, good.ID, ids["alpha"], ids["beta"])
	mustGrantAuthServers(t, store, disabled.ID, ids["alpha"])
	mustGrantAuthServers(t, store, expiredKey.ID, ids["alpha"])
	if _, err := store.UpdateAPIKey(context.Background(), disabled.ID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable key: %v", err)
	}

	cases := []struct {
		name    string
		headers map[string]string
		wantKey uint
	}{
		{"x-api-key 优先", map[string]string{
			"x-api-key": "sk-good", "Authorization": "Bearer sk-disabled",
		}, good.ID},
		{"Bearer 回落", map[string]string{"Authorization": "Bearer sk-good"}, good.ID},
		{"缺失凭据", map[string]string{}, 0},
		{"无效凭据", map[string]string{"x-api-key": "sk-unknown"}, 0},
		{"停用密钥", map[string]string{"x-api-key": "sk-disabled"}, 0},
		{"过期密钥", map[string]string{"x-api-key": "sk-expired"}, 0},
		{"Authorization 非 Bearer", map[string]string{"Authorization": "Basic sk-good"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			key, scope, ok := g.authKeyMCP(rec, authTestRequest(http.MethodPost, "/mcp", "", tc.headers))
			if tc.wantKey == 0 {
				if ok || key != nil || scope != nil {
					t.Fatalf("应拒绝请求，实得 ok=%v key=%+v scope=%+v", ok, key, scope)
				}
				assertMCPErrorBody(t, rec, http.StatusUnauthorized)
				return
			}
			if !ok || key == nil || key.ID != tc.wantKey || scope == nil {
				t.Fatalf("准入失败: ok=%v key=%+v scope=%+v body=%s", ok, key, scope, rec.Body.String())
			}
			if scope.KeyID != key.ID || scope.UserID != key.UserID || scope.GroupID != key.GroupID {
				t.Errorf("Scope 身份 = %+v, want key=%d user=%d group=%d",
					scope, key.ID, key.UserID, key.GroupID)
			}
			if got := authScopeNames(scope); !slices.Equal(got, []string{"alpha", "beta"}) {
				t.Errorf("Scope.Servers = %v, want [alpha beta]", got)
			}
			if rec.Code != http.StatusOK {
				t.Errorf("准入不应写出响应，实得 status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}

	// 过期拒绝须记录首次观测时间（与 internal/proxy/rejectExpiredKey 同一去重写法）。
	stored, err := store.GetAPIKeyByID(context.Background(), expiredKey.ID)
	if err != nil {
		t.Fatalf("GetAPIKeyByID: %v", err)
	}
	if stored.ExpiredAt == nil {
		t.Error("过期密钥应记录 ExpiredAt 首次观测时间")
	}
}

// TestAuthKeyMCPExpiredEventEmittedOnce 覆盖 key.expired 事件只在首次过期拒绝时发出一次。
func TestAuthKeyMCPExpiredEventEmittedOnce(t *testing.T) {
	allowLoopbackUpstreams(t) // 回环 httptest 接收端与 provider.SetAllowPrivateUpstreams 复用同一开关
	g, store, ids := newAuthTestGateway(t)
	expired := time.Now().Add(-time.Hour).UTC()
	key := mustCreateAuthKey(t, store, "expired-event", "sk-expired-event", &expired)
	mustGrantAuthServers(t, store, key.ID, ids["alpha"])

	var hits atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(receiver.Close)
	if err := store.CreateWebhook(context.Background(), &model.Webhook{
		Name: "hook", URL: receiver.URL, Secret: "s", EventTypes: "[]", Enabled: true,
	}); err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}
	d := event.NewDispatcher(store, 16)
	d.Start()
	event.SetDefault(d)
	t.Cleanup(func() {
		event.SetDefault(nil)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		d.Stop(ctx)
	})

	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		_, _, ok := g.authKeyMCP(rec, authTestRequest(http.MethodPost, "/mcp", "",
			map[string]string{"x-api-key": "sk-expired-event"}))
		if ok {
			t.Fatal("过期密钥不应准入")
		}
		assertMCPErrorBody(t, rec, http.StatusUnauthorized)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && hits.Load() < 1 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("key.expired 投递次数 = %d, want 1", got)
	}
}

// TestScopeIntersection 覆盖聚合端点的收窄语义与单服务器端点的 403。
func TestScopeIntersection(t *testing.T) {
	g, store, ids := newAuthTestGateway(t)
	key := mustCreateAuthKey(t, store, "scoped", "sk-scoped", nil)
	mustGrantAuthServers(t, store, key.ID, ids["alpha"], ids["beta"])
	mustCreateAuthKey(t, store, "no-grant", "sk-no-grant", nil)
	hdr := func(token string) map[string]string { return map[string]string{"x-api-key": token} }

	cases := []struct {
		name    string
		target  string
		server  string
		headers map[string]string
		want    []string
	}{
		{"聚合默认全部授权", "/mcp", "", hdr("sk-scoped"), []string{"alpha", "beta"}},
		{"servers 查询只收窄", "/mcp?servers=alpha", "", hdr("sk-scoped"), []string{"alpha"}},
		{"servers 查询不扩大", "/mcp?servers=alpha,gamma", "", hdr("sk-scoped"), []string{"alpha"}},
		{"servers 查询带空白", "/mcp?servers=%20beta%20,%20gamma%20", "", hdr("sk-scoped"), []string{"beta"}},
		{"x-mcp-servers 头只收窄", "/mcp", "",
			map[string]string{"x-api-key": "sk-scoped", "x-mcp-servers": "beta,gamma"}, []string{"beta"}},
		{"查询与头同时存在取查询", "/mcp?servers=alpha", "",
			map[string]string{"x-api-key": "sk-scoped", "x-mcp-servers": "beta"}, []string{"alpha"}},
		{"查询全未授权得空范围", "/mcp?servers=gamma", "", hdr("sk-scoped"), []string{}},
		{"无授权密钥得空范围", "/mcp", "", hdr("sk-no-grant"), []string{}},
		{"单服务器端点授权内", "/mcp/alpha", "alpha", hdr("sk-scoped"), []string{"alpha"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			_, scope, ok := g.authKeyMCP(rec, authTestRequest(http.MethodPost, tc.target, tc.server, tc.headers))
			if !ok || scope == nil {
				t.Fatalf("准入失败: ok=%v body=%s", ok, rec.Body.String())
			}
			if got := authScopeNames(scope); !slices.Equal(got, tc.want) {
				t.Errorf("Scope.Servers = %v, want %v", got, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		server string
		token  string
	}{
		{"单服务器未授权", "gamma", "sk-scoped"},
		{"单服务器不存在", "unknown", "sk-scoped"},
		{"无授权密钥的单服务器端点", "alpha", "sk-no-grant"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			keyOut, scope, ok := g.authKeyMCP(rec, authTestRequest(http.MethodPost, "/mcp/"+tc.server,
				tc.server, hdr(tc.token)))
			if ok || keyOut != nil || scope != nil {
				t.Fatalf("应拒绝: ok=%v key=%+v scope=%+v", ok, keyOut, scope)
			}
			assertMCPErrorBody(t, rec, http.StatusForbidden)
		})
	}

	// 授权行残留（注册表里已停用/已删除的服务器 ID）不得凭空扩大范围。
	if err := store.DeleteMCPServer(context.Background(), ids["beta"]); err != nil {
		t.Fatalf("DeleteMCPServer: %v", err)
	}
	if err := g.ReloadRegistry(context.Background()); err != nil {
		t.Fatalf("ReloadRegistry: %v", err)
	}
	mustGrantAuthServers(t, store, key.ID, ids["alpha"], 999999)
	rec := httptest.NewRecorder()
	_, scope, ok := g.authKeyMCP(rec, authTestRequest(http.MethodPost, "/mcp", "", hdr("sk-scoped")))
	if !ok {
		t.Fatalf("准入失败: %s", rec.Body.String())
	}
	if got := authScopeNames(scope); !slices.Equal(got, []string{"alpha"}) {
		t.Errorf("注册表外的残留授权行不得进入范围: %v", got)
	}
}

// TestRequestIDHeader 覆盖 32 位 hex 响应头、逐请求唯一、与 Scope.RequestID 对齐及 generate-if-empty。
func TestRequestIDHeader(t *testing.T) {
	g, store, ids := newAuthTestGateway(t)
	key := mustCreateAuthKey(t, store, "req-id", "sk-req-id", nil)
	mustGrantAuthServers(t, store, key.ID, ids["alpha"])
	headers := map[string]string{"x-api-key": "sk-req-id"}

	rec := httptest.NewRecorder()
	_, scope, ok := g.authKeyMCP(rec, authTestRequest(http.MethodPost, "/mcp", "", headers))
	if !ok || scope == nil {
		t.Fatalf("准入失败: %s", rec.Body.String())
	}
	id := rec.Header().Get(requestlog.RequestIDHeader)
	if !isHex32(id) {
		t.Fatalf("%s = %q, want 32 位 hex", requestlog.RequestIDHeader, id)
	}
	if scope.RequestID != id {
		t.Errorf("Scope.RequestID = %q, want %q", scope.RequestID, id)
	}

	rec2 := httptest.NewRecorder()
	_, scope2, ok := g.authKeyMCP(rec2, authTestRequest(http.MethodDelete, "/mcp", "", headers))
	if !ok || scope2 == nil {
		t.Fatalf("准入失败: %s", rec2.Body.String())
	}
	id2 := rec2.Header().Get(requestlog.RequestIDHeader)
	if !isHex32(id2) || id2 == id {
		t.Errorf("第二次请求 ID = %q, 应为新的 32 位 hex", id2)
	}
	if scope2.RequestID != id2 {
		t.Errorf("Scope.RequestID = %q, want %q", scope2.RequestID, id2)
	}

	// 外层已写请求 ID 时沿用，不重复生成（与 requestlog.Middleware 的 generate-if-empty 一致）。
	const preset = "0123456789abcdef0123456789abcdef"
	rec3 := httptest.NewRecorder()
	rec3.Header().Set(requestlog.RequestIDHeader, preset)
	_, scope3, ok := g.authKeyMCP(rec3, authTestRequest(http.MethodPost, "/mcp", "", headers))
	if !ok || scope3.RequestID != preset || rec3.Header().Get(requestlog.RequestIDHeader) != preset {
		t.Fatalf("外层请求 ID 应被沿用: scope=%+v header=%q", scope3, rec3.Header().Get(requestlog.RequestIDHeader))
	}

	// 鉴权失败也回请求 ID，便于客户端与审计对账。
	rec4 := httptest.NewRecorder()
	_, _, ok = g.authKeyMCP(rec4, authTestRequest(http.MethodPost, "/mcp", "", nil))
	if ok || !isHex32(rec4.Header().Get(requestlog.RequestIDHeader)) {
		t.Fatalf("401 响应也应带 32 位 hex 请求 ID，实得 %q", rec4.Header().Get(requestlog.RequestIDHeader))
	}
}

func isHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// TestAuthKeyMCPSessionMismatch 覆盖已知会话绑定身份不符时的兜底拒绝（SSE 401 由传输包装层先给出）。
func TestAuthKeyMCPSessionMismatch(t *testing.T) {
	g, store, ids := newAuthTestGateway(t)
	keyA := mustCreateAuthKey(t, store, "session-a", "sk-session-a", nil)
	keyB := mustCreateAuthKey(t, store, "session-b", "sk-session-b", nil)
	mustGrantAuthServers(t, store, keyA.ID, ids["alpha"])
	mustGrantAuthServers(t, store, keyB.ID, ids["beta"])

	scopeA := &Scope{KeyID: keyA.ID, UserID: keyA.UserID, GroupID: keyA.GroupID}
	g.bindSession("sess-1", scopeA)

	// 同 key 带会话 id 放行。
	rec := httptest.NewRecorder()
	_, scope, ok := g.authKeyMCP(rec, authTestRequest(http.MethodPost, "/mcp", "",
		map[string]string{"x-api-key": "sk-session-a", streamableSessionHeader: "sess-1"}))
	if !ok || scope == nil || scope.KeyID != keyA.ID {
		t.Fatalf("同 key 会话应放行: ok=%v scope=%+v body=%s", ok, scope, rec.Body.String())
	}

	// 换 key 复用会话 id 必须拒绝。
	rec = httptest.NewRecorder()
	_, _, ok = g.authKeyMCP(rec, authTestRequest(http.MethodPost, "/mcp", "",
		map[string]string{"x-api-key": "sk-session-b", streamableSessionHeader: "sess-1"}))
	if ok {
		t.Fatal("换 key 复用会话 id 不应准入")
	}
	assertMCPErrorBody(t, rec, http.StatusForbidden)

	// 未知会话 id 不在此处凭空判定身份（绑定/复核由传输包装层负责）。
	rec = httptest.NewRecorder()
	_, _, ok = g.authKeyMCP(rec, authTestRequest(http.MethodPost, "/mcp", "",
		map[string]string{"x-api-key": "sk-session-b", streamableSessionHeader: "sess-unknown"}))
	if !ok {
		t.Fatalf("未知会话 id 应由传输包装层复核，实得 %s", rec.Body.String())
	}
}
