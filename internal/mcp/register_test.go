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

// Package mcp_test 以黑盒方式测试下游路由与 SDK handler 装配：经 Register + httptest 走真实 HTTP。
package mcp_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"aigate/internal/mcp"
	"aigate/internal/model"
)

const (
	registerTokenA      = "sk-register-a"
	registerTokenB      = "sk-register-b"
	registerServerName  = "alpha"
	registerSessionHdr  = "Mcp-Session-Id"
	initializeRequest   = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"register-test","version":"1"}}}`
	jsonRPCNotification = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
)

// registerFixture 起一套隔离夹具：临时 SQLite、一台已启用服务器、两把不同身份的密钥与真实 mux。
type registerFixture struct {
	gateway    *mcp.Gateway
	mux        *http.ServeMux
	tokenA     string
	tokenB     string
	serverName string
}

func newRegisterFixture(t *testing.T) *registerFixture {
	t.Helper()
	store, _ := newTestStore(t)
	srv := mustCreateMCPServer(t, store, newMCPServer(registerServerName))
	for _, tc := range []struct {
		name            string
		token           string
		userID, groupID uint
	}{
		{"key-a", registerTokenA, 7, 3},
		{"key-b", registerTokenB, 8, 4},
	} {
		key := &model.APIKey{
			Name: tc.name, UserID: tc.userID, GroupID: tc.groupID,
			ProxyTokenHash: model.HashToken(tc.token), ProxyTokenPrefix: tc.token[:6], Enabled: true,
		}
		if err := store.CreateAPIKeyWithServiceModels(context.Background(), key, nil); err != nil {
			t.Fatalf("CreateAPIKey(%q): %v", tc.name, err)
		}
		if err := store.ReplaceKeyMCPServers(context.Background(), key.ID,
			[]model.APIKeyMCPServer{{MCPServerID: srv.ID, AllowedTools: "[]"}}); err != nil {
			t.Fatalf("ReplaceKeyMCPServers(%q): %v", tc.name, err)
		}
	}
	gw := mcp.NewGateway(store)
	if err := gw.ReloadRegistry(context.Background()); err != nil {
		t.Fatalf("ReloadRegistry: %v", err)
	}
	f := &registerFixture{gateway: gw, tokenA: registerTokenA, tokenB: registerTokenB, serverName: registerServerName}
	f.mux = newAssemblyMux()
	gw.Register(f.mux)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := gw.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return f
}

// newAssemblyMux 复刻 cmd/aigate 的子树形状，确保 /mcp/{name} 通配注册不与 /admin/、/ui/、/ 冲突。
func newAssemblyMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/admin/", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/ui/", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	return mux
}

// request 构造一次 MCP HTTP 请求并直接打到夹具的 mux 上。
func (f *registerFixture) request(t *testing.T, method, target, token string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, target, body)
	if token != "" {
		r.Header.Set("x-api-key", token)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, r)
	return rec
}

// cancelledGET 让 SSE 建流请求立即结束，避免阻塞在 SDK 的悬挂 GET 上。
func (f *registerFixture) cancelledGET(t *testing.T, target, token string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.Header.Set("x-api-key", token)
	// 用短 deadline 而非立即取消：鉴权要能查库，建流后 SDK 会在 ctx 结束时收尾。
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, r.WithContext(ctx))
	return rec
}

func assertMux404(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "404 page not found") {
		t.Fatalf("应为 mux 默认 404，实得 status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func assertRouteHit(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code == http.StatusNotFound && strings.Contains(rec.Body.String(), "404 page not found") {
		t.Fatalf("路由未命中（mux 默认 404）: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Code != want {
		t.Fatalf("status = %d, want %d (body=%q)", rec.Code, want, rec.Body.String())
	}
}

// TestRegisterRouteMatrix 覆盖 §8.8 的 9 条路由、/mcp/enabled 免鉴权只回布尔值、/mcp/a/b 保持 404。
func TestRegisterRouteMatrix(t *testing.T) {
	f := newRegisterFixture(t)
	cases := []struct {
		name    string
		method  string
		target  string
		token   string
		body    string
		headers map[string]string
		want    int
	}{
		{"聚合 POST", http.MethodPost, "/mcp", f.tokenA, initializeRequest, nil, http.StatusOK},
		{"聚合 GET", http.MethodGet, "/mcp", f.tokenA, "", nil, http.StatusBadRequest},
		{"聚合 DELETE", http.MethodDelete, "/mcp", f.tokenA, "", nil, http.StatusBadRequest},
		{"enabled 免鉴权", http.MethodGet, "/mcp/enabled", "", "", nil, http.StatusOK},
		{"单服务器 POST", http.MethodPost, "/mcp/" + f.serverName, f.tokenA, initializeRequest, nil, http.StatusOK},
		{"单服务器 GET", http.MethodGet, "/mcp/" + f.serverName, f.tokenA, "", nil, http.StatusBadRequest},
		{"单服务器 DELETE", http.MethodDelete, "/mcp/" + f.serverName, f.tokenA, "", nil, http.StatusBadRequest},
		{"SSE POST", http.MethodPost, "/mcp/sse", f.tokenA, jsonRPCNotification, nil, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := f.request(t, tc.method, tc.target, tc.token, strings.NewReader(tc.body), tc.headers)
			assertRouteHit(t, rec, tc.want)
		})
	}

	t.Run("SSE GET 建流", func(t *testing.T) {
		rec := f.cancelledGET(t, "/mcp/sse", f.tokenA)
		assertRouteHit(t, rec, http.StatusOK)
		if !strings.Contains(rec.Body.String(), "event: endpoint") {
			t.Fatalf("SSE 建流应给出 endpoint 事件，实得 %q", rec.Body.String())
		}
	})

	t.Run("enabled 只回布尔值", func(t *testing.T) {
		rec := f.request(t, http.MethodGet, "/mcp/enabled", "", nil, nil)
		assertRouteHit(t, rec, http.StatusOK)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode /mcp/enabled: %v (body=%q)", err, rec.Body.String())
		}
		if len(body) != 1 || body["enabled"] != true {
			t.Fatalf("/mcp/enabled 只能返回 {\"enabled\":true}，实得 %v", body)
		}
	})

	assertMux404(t, f.request(t, http.MethodPost, "/mcp/a/b", f.tokenA, strings.NewReader(initializeRequest), nil))
}

// TestDisabledGatewayRegistersNothing 覆盖「未启用时不调 Register，MCP 路径一律 404」的装配层约定。
func TestDisabledGatewayRegistersNothing(t *testing.T) {
	bare := newAssemblyMux()
	for _, target := range []string{"/mcp", "/mcp/enabled", "/mcp/sse", "/mcp/" + registerServerName} {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.Header.Set("x-api-key", registerTokenA)
		rec := httptest.NewRecorder()
		bare.ServeHTTP(rec, r)
		assertMux404(t, rec)
	}

	f := newRegisterFixture(t)
	rec := f.request(t, http.MethodGet, "/mcp/enabled", "", nil, nil)
	assertRouteHit(t, rec, http.StatusOK)
	// 注册后 /mcp 由包装层接管；缺凭据得 401，不是 mux 的 404。
	rec = f.request(t, http.MethodGet, "/mcp", "", nil, nil)
	assertRouteHit(t, rec, http.StatusUnauthorized)
}

// TestBodyLimit 覆盖 8 MiB 上限：超过得 413，恰好 8 MiB 由 SDK 按非法 JSON 处理。
func TestBodyLimit(t *testing.T) {
	f := newRegisterFixture(t)
	rec := f.request(t, http.MethodPost, "/mcp", f.tokenA, bytes.NewReader(bytes.Repeat([]byte("a"), 8<<20+1)), nil)
	assertRouteHit(t, rec, http.StatusRequestEntityTooLarge)
	rec = f.request(t, http.MethodPost, "/mcp", f.tokenA, bytes.NewReader(bytes.Repeat([]byte("a"), 8<<20)), nil)
	assertRouteHit(t, rec, http.StatusBadRequest)

	// SSE 传输共用同一上限：需先建一条真实 SSE 流拿到 sessionid。
	t.Run("SSE POST 同上限", func(t *testing.T) {
		server := httptest.NewServer(f.mux)
		t.Cleanup(server.Close)
		id := openSSEStream(t, server.URL, f.tokenA)
		rec := f.request(t, http.MethodPost, "/mcp/sse?sessionid="+url.QueryEscape(id), f.tokenA,
			bytes.NewReader(bytes.Repeat([]byte("a"), 8<<20+1)), nil)
		assertRouteHit(t, rec, http.StatusRequestEntityTooLarge)
	})
}

// TestCapabilitiesAdvertiseTools 覆盖 §8.7 的显式 tools 能力声明（不注册任何静态工具）。
func TestCapabilitiesAdvertiseTools(t *testing.T) {
	f := newRegisterFixture(t)
	rec := f.request(t, http.MethodPost, "/mcp", f.tokenA, strings.NewReader(initializeRequest), nil)
	assertRouteHit(t, rec, http.StatusOK)
	var result struct {
		Result struct {
			Capabilities map[string]json.RawMessage `json:"capabilities"`
			ServerInfo   struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	data := sseData(t, rec.Body.String())
	if err := json.Unmarshal([]byte(data), &result); err != nil {
		t.Fatalf("decode initialize result: %v (data=%q)", err, data)
	}
	tools, ok := result.Result.Capabilities["tools"]
	if !ok || string(tools) == "null" {
		t.Fatalf("capabilities 必须含 tools，实得 %v", result.Result.Capabilities)
	}
	if _, ok := result.Result.Capabilities["prompts"]; ok {
		t.Error("M1 不代理 prompts，不应声明 prompts 能力")
	}
	if _, ok := result.Result.Capabilities["resources"]; ok {
		t.Error("M1 不代理 resources，不应声明 resources 能力")
	}
	if result.Result.ServerInfo.Name != "aigate-mcp" {
		t.Errorf("serverInfo.name = %q, want aigate-mcp", result.Result.ServerInfo.Name)
	}
}

// sseData 取 SSE 响应里第一条 data 行的内容。
func sseData(t *testing.T, body string) string {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "data: ") {
			return strings.TrimPrefix(line, "data: ")
		}
	}
	t.Fatalf("响应中没有 SSE data 行: %q", body)
	return ""
}

// TestStreamableSessionBinding 覆盖建连绑定、逐请求复核、换 key 403、未绑定 id fail-closed 与 DELETE 解绑。
func TestStreamableSessionBinding(t *testing.T) {
	f := newRegisterFixture(t)
	init := f.request(t, http.MethodPost, "/mcp", f.tokenA, strings.NewReader(initializeRequest), nil)
	assertRouteHit(t, init, http.StatusOK)
	id := init.Header().Get(registerSessionHdr)
	if id == "" {
		t.Fatal("initialize 响应应带 Mcp-Session-Id")
	}
	hdr := map[string]string{registerSessionHdr: id}

	// 同 key 复用会话放行（tools/list 由 SDK 静态路径响应，Task 9 再短路）。
	rec := f.request(t, http.MethodPost, "/mcp", f.tokenA,
		strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`), hdr)
	assertRouteHit(t, rec, http.StatusOK)

	// 换 key 复用会话 id 得 403，不得复用别人的工具范围。
	rec = f.request(t, http.MethodPost, "/mcp", f.tokenB,
		strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`), hdr)
	assertRouteHit(t, rec, http.StatusForbidden)

	// 未绑定会话 id 一律 fail-closed（包装层 checkSession 返回 false）。
	rec = f.request(t, http.MethodPost, "/mcp", f.tokenA,
		strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`),
		map[string]string{registerSessionHdr: "unbound-session"})
	assertRouteHit(t, rec, http.StatusForbidden)
	// GET/DELETE 同样先复核（未绑定 id 得 403，而非 SDK 自己的 404）。
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		rec = f.request(t, method, "/mcp", f.tokenA, nil,
			map[string]string{registerSessionHdr: "unbound-session"})
		assertRouteHit(t, rec, http.StatusForbidden)
	}

	// DELETE 结束会话并解绑；之后带同一 id 的请求不再通过本层复核。
	rec = f.request(t, http.MethodDelete, "/mcp", f.tokenA, nil, hdr)
	assertRouteHit(t, rec, http.StatusNoContent)
	rec = f.request(t, http.MethodPost, "/mcp", f.tokenA,
		strings.NewReader(`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`), hdr)
	assertRouteHit(t, rec, http.StatusForbidden)
}

// TestSSESessionBinding 覆盖 SSE 建流绑定、同 key POST、换 key 401 与未绑定 id 的 401。
func TestSSESessionBinding(t *testing.T) {
	f := newRegisterFixture(t)
	server := httptest.NewServer(f.mux)
	t.Cleanup(server.Close)
	id := openSSEStream(t, server.URL, f.tokenA)
	target := "/mcp/sse?sessionid=" + url.QueryEscape(id)

	// 同一把 key 的消息回传被 SDK 接收（202 Accepted）。
	rec := f.request(t, http.MethodPost, target, f.tokenA, strings.NewReader(jsonRPCNotification), nil)
	assertRouteHit(t, rec, http.StatusAccepted)

	// 换 key 复用 session id：SSE 口径是 401（不是 authKeyMCP 兜底的 403）。
	rec = f.request(t, http.MethodPost, target, f.tokenB, strings.NewReader(jsonRPCNotification), nil)
	assertRouteHit(t, rec, http.StatusUnauthorized)
	var errBody map[string]map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode 401 body: %v (body=%q)", err, rec.Body.String())
	}
	if errBody["error"]["code"] != float64(http.StatusUnauthorized) {
		t.Errorf("错误体 code 应与 401 对齐，实得 %v", errBody["error"])
	}

	// 未绑定会话 id 同样 fail-closed 得 401。
	rec = f.request(t, http.MethodPost, "/mcp/sse?sessionid=unbound-session", f.tokenA,
		strings.NewReader(jsonRPCNotification), nil)
	assertRouteHit(t, rec, http.StatusUnauthorized)
}

// openSSEStream 用真实 HTTP 客户端起一条 SSE 建流，读出 endpoint 事件里的 sessionid。
func openSSEStream(t *testing.T, base, token string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+"/mcp/sse", nil)
	if err != nil {
		t.Fatalf("new SSE GET: %v", err)
	}
	req.Header.Set("x-api-key", token)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("SSE GET: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE GET status = %d", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	var event, data string
	for i := 0; i < 10; i++ {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE event: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "event: ") {
			event = strings.TrimPrefix(line, "event: ")
		}
		if strings.HasPrefix(line, "data: ") {
			data = strings.TrimPrefix(line, "data: ")
		}
		if line == "" {
			break
		}
	}
	if event != "endpoint" {
		t.Fatalf("首个 SSE 事件应为 endpoint，实得 %q (data=%q)", event, data)
	}
	u, err := url.Parse(data)
	if err != nil {
		t.Fatalf("parse endpoint %q: %v", data, err)
	}
	id := u.Query().Get("sessionid")
	if id == "" {
		t.Fatalf("endpoint 事件缺少 sessionid: %q", data)
	}
	return id
}

// TestCloseReleasesSessions 覆盖停机预算下的 Close 与会话绑定清理。
func TestCloseReleasesSessions(t *testing.T) {
	f := newRegisterFixture(t)
	init := f.request(t, http.MethodPost, "/mcp", f.tokenA, strings.NewReader(initializeRequest), nil)
	assertRouteHit(t, init, http.StatusOK)
	id := init.Header().Get(registerSessionHdr)
	if id == "" {
		t.Fatal("initialize 响应应带 Mcp-Session-Id")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := f.gateway.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	rec := f.request(t, http.MethodPost, "/mcp", f.tokenA,
		strings.NewReader(`{"jsonrpc":"2.0","id":6,"method":"tools/list"}`),
		map[string]string{registerSessionHdr: id})
	assertRouteHit(t, rec, http.StatusForbidden)
	// Close 不注销路由，探测端点仍可用。
	assertRouteHit(t, f.request(t, http.MethodGet, "/mcp/enabled", "", nil, nil), http.StatusOK)
}

// readSSEEndpointID 读 SSE 建流的首个 endpoint 事件并取出 sessionid。
func readSSEEndpointID(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	for i := 0; i < 10; i++ {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE endpoint: %v", err)
		}
		data, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "data: ")
		if !ok {
			continue
		}
		u, err := url.Parse(data)
		if err == nil && u.Query().Get("sessionid") != "" {
			return u.Query().Get("sessionid")
		}
	}
	t.Fatal("SSE 建流未给出 sessionid")
	return ""
}

// TestSSESessionUnboundWhenStreamEnds 断言 SSE GET 结束时网关按捕获的 session id 解绑，
// 不把 sync.Map 条目与 *Scope 留在内存里（final review I3）。
func TestSSESessionUnboundWhenStreamEnds(t *testing.T) {
	f := newRegisterFixture(t)
	server := httptest.NewServer(f.mux)
	t.Cleanup(server.Close)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/mcp/sse", nil)
	if err != nil {
		t.Fatalf("new SSE GET: %v", err)
	}
	req.Header.Set("x-api-key", f.tokenA)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("SSE GET: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		t.Fatalf("SSE GET status = %d", resp.StatusCode)
	}
	id := readSSEEndpointID(t, bufio.NewReader(resp.Body))
	target := "/mcp/sse?sessionid=" + url.QueryEscape(id)

	// 建流期间绑定有效；同一把 key 的回传被 SDK 接收。
	rec := f.request(t, http.MethodPost, target, f.tokenA, strings.NewReader(jsonRPCNotification), nil)
	assertRouteHit(t, rec, http.StatusAccepted)

	// 结束 GET（等价于客户端断流）：包装层返回时应立刻解绑。
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close SSE body: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		rec = f.request(t, http.MethodPost, target, f.tokenA, strings.NewReader(jsonRPCNotification), nil)
		if rec.Code == http.StatusUnauthorized {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("SSE 流结束后会话仍未解绑，最后一次 status=%d (body=%q)", rec.Code, rec.Body.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
