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

// Package mcp_test 以黑盒方式测试 tools/list 与 tools/call 中间件：真实 SDK 上游 + 真实下游 HTTP。
package mcp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"aigate/internal/mcp"
	"aigate/internal/model"
	"aigate/internal/provider"
)

const (
	toolsTokenA       = "sk-tools-a"
	toolsTokenB       = "sk-tools-b"
	toolsSessionHdr   = "Mcp-Session-Id"
	toolsInitBody     = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"tools-test","version":"1"}}}`
	toolsInitialized  = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	toolsListBody     = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	toolsListID3Body  = `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`
	msgAllFailed      = "every MCP server in scope failed to list tools"
	msgCredentialGone = "upstream credential unavailable"
)

// toolsFixture 提供临时库、两把密钥、真实上游 URL 对应的注册表与已挂载的下游 mux。
type toolsFixture struct {
	store   *model.Store
	gateway *mcp.Gateway
	mux     *http.ServeMux
	servers map[string]*model.MCPServer
	keyID   map[string]uint
}

type toolsServerSpec struct {
	name         string
	url          string
	authMode     string
	credentialID uint
}

// allowToolsLoopback 放行 httptest 的回环上游，测试结束还原全局开关（禁 t.Parallel）。
func allowToolsLoopback(t *testing.T) {
	t.Helper()
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })
}

// startToolsUpstream 用同一 SDK 起真的 Streamable HTTP 上游；pageSize 制造 cursor 分页。
func startToolsUpstream(t *testing.T, names []string, pageSize int, errorTools map[string]bool) string {
	t.Helper()
	handler := newToolsUpstreamHandler(names, pageSize, errorTools)
	up := httptest.NewServer(handler)
	t.Cleanup(up.Close)
	return up.URL
}

func newToolsUpstreamHandler(names []string, pageSize int, errorTools map[string]bool) http.Handler {
	opts := &sdkmcp.ServerOptions{}
	if pageSize > 0 {
		opts.PageSize = pageSize
	}
	sdk := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "tools-upstream", Version: "v0.1.0"}, opts)
	for _, name := range names {
		toolName := name
		sdkmcp.AddTool(sdk, &sdkmcp.Tool{Name: toolName, Description: "mock tool " + toolName},
			func(_ context.Context, _ *sdkmcp.CallToolRequest, in struct {
				Msg string `json:"msg"`
			}) (*sdkmcp.CallToolResult, any, error) {
				return &sdkmcp.CallToolResult{
					Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: toolName + ":" + in.Msg}},
					IsError: errorTools[toolName],
				}, nil, nil
			})
	}
	return sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return sdk }, nil)
}

// startToolsUpstreamCapturing 记录上游每次请求收到的内部收窄头（应恒为空）。
func startToolsUpstreamCapturing(t *testing.T, names []string) (string, func() []string) {
	t.Helper()
	handler := newToolsUpstreamHandler(names, 0, nil)
	var mu sync.Mutex
	var seen []string
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("X-Aigate-Mcp-Scope"))
		mu.Unlock()
		handler.ServeHTTP(w, r)
	})
	up := httptest.NewServer(wrapped)
	t.Cleanup(up.Close)
	return up.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

// newToolsCredential 入库一条凭据（enabled=false 用在凭据不可用用例）。
func newToolsCredential(t *testing.T, store *model.Store, enabled bool) uint {
	t.Helper()
	cred := &model.Credential{Name: "tools-upstream", Enabled: enabled}
	if err := cred.SetSecrets([]model.SecretItem{{Key: "Authorization", Value: "Bearer plain-secret"}}); err != nil {
		t.Fatalf("SetSecrets: %v", err)
	}
	if err := store.CreateCredential(context.Background(), cred); err != nil {
		t.Fatalf("CreateCredential: %v", err)
	}
	if !enabled {
		if _, err := store.UpdateCredential(context.Background(), cred.ID, map[string]any{"enabled": false}); err != nil {
			t.Fatalf("disable credential: %v", err)
		}
	}
	return cred.ID
}

func newToolsFixture(t *testing.T, specs ...toolsServerSpec) *toolsFixture {
	t.Helper()
	allowToolsLoopback(t)
	store, _ := newTestStore(t)
	f := &toolsFixture{
		store: store, mux: newAssemblyMux(),
		servers: map[string]*model.MCPServer{}, keyID: map[string]uint{},
	}
	for _, spec := range specs {
		row := newMCPServer(spec.name)
		row.URL = spec.url
		if spec.authMode != "" {
			row.AuthMode = spec.authMode
			row.CredentialID = spec.credentialID
		}
		f.servers[spec.name] = mustCreateMCPServer(t, store, row)
	}
	for i, token := range []string{toolsTokenA, toolsTokenB} {
		key := &model.APIKey{
			Name: "tools-key-" + token, UserID: uint(7 + i), GroupID: 3,
			ProxyTokenHash: model.HashToken(token), ProxyTokenPrefix: token[:6], Enabled: true,
		}
		if err := store.CreateAPIKeyWithServiceModels(context.Background(), key, nil); err != nil {
			t.Fatalf("CreateAPIKey(%q): %v", token, err)
		}
		f.keyID[token] = key.ID
	}
	// 默认 key A 授权全部服务器，key B 无授权；各用例可自行覆盖。
	grants := make([]model.APIKeyMCPServer, 0, len(f.servers))
	for _, srv := range f.servers {
		grants = append(grants, model.APIKeyMCPServer{MCPServerID: srv.ID, AllowedTools: "[]"})
	}
	if err := store.ReplaceKeyMCPServers(context.Background(), f.keyID[toolsTokenA], grants); err != nil {
		t.Fatalf("ReplaceKeyMCPServers(key A): %v", err)
	}
	gw := mcp.NewGateway(store)
	if err := gw.ReloadRegistry(context.Background()); err != nil {
		t.Fatalf("ReloadRegistry: %v", err)
	}
	gw.Register(f.mux)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := gw.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	f.gateway = gw
	return f
}

// grant 覆盖某把密钥的服务器授权；allowed 的值为 AllowedTools JSON 数组字符串。
func (f *toolsFixture) grant(t *testing.T, token string, allowed map[string]string) {
	t.Helper()
	grants := make([]model.APIKeyMCPServer, 0, len(allowed))
	for name, tools := range allowed {
		srv, ok := f.servers[name]
		if !ok {
			t.Fatalf("未知服务器 %q", name)
		}
		grants = append(grants, model.APIKeyMCPServer{MCPServerID: srv.ID, AllowedTools: tools})
	}
	if err := f.store.ReplaceKeyMCPServers(context.Background(), f.keyID[token], grants); err != nil {
		t.Fatalf("ReplaceKeyMCPServers(%q): %v", token, err)
	}
}

func (f *toolsFixture) post(t *testing.T, token, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return f.postTo(t, "/mcp", token, body, headers)
}

func (f *toolsFixture) postTo(t *testing.T, target, token, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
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

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int64  `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// decodeRPC 兼容 SDK 的 SSE 与纯 JSON 两种响应形态。
func decodeRPC(t *testing.T, body string) rpcResponse {
	t.Helper()
	data := body
	if strings.Contains(body, "data: ") {
		data = sseData(t, body)
	}
	var resp rpcResponse
	if err := json.Unmarshal([]byte(data), &resp); err != nil {
		t.Fatalf("decode JSON-RPC response: %v (body=%q)", err, body)
	}
	return resp
}

func (f *toolsFixture) rpc(t *testing.T, token, body string, headers map[string]string) rpcResponse {
	t.Helper()
	return f.rpcTo(t, "/mcp", token, body, headers)
}

func (f *toolsFixture) rpcTo(t *testing.T, target, token, body string, headers map[string]string) rpcResponse {
	t.Helper()
	rec := f.postTo(t, target, token, body, headers)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	return decodeRPC(t, rec.Body.String())
}

// initialize 建连并返回 SDK 给出的会话 id。
func (f *toolsFixture) initialize(t *testing.T, token string) string {
	t.Helper()
	rec := f.post(t, token, toolsInitBody, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d (body=%q)", rec.Code, rec.Body.String())
	}
	id := rec.Header().Get(toolsSessionHdr)
	if id == "" {
		t.Fatal("initialize 响应缺少 Mcp-Session-Id")
	}
	return id
}

type listToolsResult struct {
	Tools []struct {
		Name string         `json:"name"`
		Meta map[string]any `json:"_meta"`
	} `json:"tools"`
	NextCursor string         `json:"nextCursor"`
	Meta       map[string]any `json:"_meta"`
}

func decodeListTools(t *testing.T, resp rpcResponse) listToolsResult {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("tools/list 返回错误: code=%d message=%q", resp.Error.Code, resp.Error.Message)
	}
	var res listToolsResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("decode tools/list result: %v", err)
	}
	return res
}

func toolNames(t *testing.T, res listToolsResult) []string {
	t.Helper()
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func callToolBody(id int, name, args string) string {
	return `{"jsonrpc":"2.0","id":` + strconv.Itoa(id) + `,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
}

// TestListToolsAggregatesWithPrefix 断言两台真实上游目录聚合成一份带前缀的列表，且密钥级 AllowedTools 生效。
func TestListToolsAggregatesWithPrefix(t *testing.T) {
	alpha := startToolsUpstream(t, []string{"echo", "slow"}, 1, nil)
	beta := startToolsUpstream(t, []string{"echo", "ping", "page"}, 1, nil)
	f := newToolsFixture(t,
		toolsServerSpec{name: "alpha", url: alpha},
		toolsServerSpec{name: "beta", url: beta})
	f.grant(t, toolsTokenA, map[string]string{"alpha": `["echo"]`, "beta": `["echo","ping"]`})
	id := f.initialize(t, toolsTokenA)

	res := decodeListTools(t, f.rpc(t, toolsTokenA, toolsListBody, map[string]string{toolsSessionHdr: id}))
	want := []string{"alpha-echo", "beta-echo", "beta-ping"}
	if got := toolNames(t, res); !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	for _, tool := range res.Tools {
		prefix := strings.SplitN(tool.Name, "-", 2)[0]
		if tool.Meta["aigate/server_name"] != prefix {
			t.Errorf("%s 的 _meta[aigate/server_name] = %v, want %q", tool.Name, tool.Meta["aigate/server_name"], prefix)
		}
	}
}

// TestListToolsPartialAndTotalFailure 断言单台失败只登记 outcomes、全部失败返回固定 -32603 且不泄漏上游 URL。
func TestListToolsPartialAndTotalFailure(t *testing.T) {
	alpha := startToolsUpstream(t, []string{"echo"}, 0, nil)
	dead := httptest.NewServer(http.NotFoundHandler())
	badURL := dead.URL + "/mcp"
	dead.Close()
	f := newToolsFixture(t,
		toolsServerSpec{name: "alpha", url: alpha},
		toolsServerSpec{name: "beta", url: badURL})
	id := f.initialize(t, toolsTokenA)

	res := decodeListTools(t, f.rpc(t, toolsTokenA, toolsListBody, map[string]string{toolsSessionHdr: id}))
	if got := toolNames(t, res); !slices.Equal(got, []string{"alpha-echo"}) {
		t.Fatalf("部分失败时 tools = %v, want [alpha-echo]", got)
	}
	outcomes, ok := res.Meta["aigate/server_outcomes"].(map[string]any)
	if !ok || outcomes["beta"] != "unreachable" {
		t.Fatalf("_meta[aigate/server_outcomes] = %v, want beta=unreachable", res.Meta)
	}

	// x-mcp-servers 逐请求收窄到唯一失败服务器：全部失败必须返回 -32603 固定文案。
	resp := f.rpc(t, toolsTokenA, toolsListID3Body,
		map[string]string{toolsSessionHdr: id, "x-mcp-servers": "beta"})
	if resp.Error == nil || resp.Error.Code != -32603 || resp.Error.Message != msgAllFailed {
		t.Fatalf("全部失败响应 = %+v, want -32603 %q", resp.Error, msgAllFailed)
	}
	if strings.Contains(resp.Error.Message, badURL) {
		t.Error("-32603 不应泄漏上游 URL")
	}
}

// TestListToolsNoNextCursor 断言上游 cursor 分页取全后下游仍不分页。
func TestListToolsNoNextCursor(t *testing.T) {
	up := startToolsUpstream(t, []string{"echo", "slow", "page"}, 1, nil)
	f := newToolsFixture(t, toolsServerSpec{name: "alpha", url: up})
	id := f.initialize(t, toolsTokenA)

	resp := f.rpc(t, toolsTokenA, toolsListBody, map[string]string{toolsSessionHdr: id})
	res := decodeListTools(t, resp)
	if got := toolNames(t, res); !slices.Equal(got, []string{"alpha-echo", "alpha-page", "alpha-slow"}) {
		t.Fatalf("tools = %v, want 上游全部三页工具", got)
	}
	if res.NextCursor != "" || strings.Contains(string(resp.Result), `"nextCursor"`) {
		t.Fatalf("下游不得返回 nextCursor: %s", resp.Result)
	}
}

// TestCallToolErrors 覆盖未知工具、未授权工具、调用期过滤复核与凭据不可用。
func TestCallToolErrors(t *testing.T) {
	alpha := startToolsUpstream(t, []string{"echo", "slow"}, 0, nil)
	beta := startToolsUpstream(t, []string{"ping"}, 0, nil)
	dead := httptest.NewServer(http.NotFoundHandler())
	badURL := dead.URL + "/mcp"
	dead.Close()
	f := newToolsFixture(t,
		toolsServerSpec{name: "alpha", url: alpha},
		toolsServerSpec{name: "beta", url: beta},
		toolsServerSpec{name: "delta", url: badURL})
	// gamma 只有停用凭据，无需真实上游。
	disabled := newToolsCredential(t, f.store, false)
	f.servers["gamma"] = mustCreateMCPServer(t, f.store, func() *model.MCPServer {
		row := newMCPServer("gamma")
		row.AuthMode = "credential"
		row.CredentialID = disabled
		return row
	}())
	if err := f.gateway.ReloadRegistry(context.Background()); err != nil {
		t.Fatalf("ReloadRegistry: %v", err)
	}
	f.grant(t, toolsTokenA, map[string]string{"alpha": `["echo"]`, "gamma": "[]", "delta": "[]"})
	id := f.initialize(t, toolsTokenA)
	hdr := map[string]string{toolsSessionHdr: id}

	cases := []struct {
		name, tool string
		code       int64
		message    string
	}{
		{"未知工具", "unknown-echo", -32602, "unknown tool 'unknown-echo'"},
		{"未授权服务器", "beta-ping", -32602, "tool 'beta-ping' is not available to this key"},
		{"调用期过滤复核", "alpha-slow", -32602, "tool 'alpha-slow' is not available to this key"},
		{"凭据不可用", "gamma-echo", -32603, msgCredentialGone},
		{"上游连接失败", "delta-echo", -32603, "failed to reach MCP server 'delta'"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := f.rpc(t, toolsTokenA, callToolBody(10+i, tc.tool, `{}`), hdr)
			if resp.Error == nil || resp.Error.Code != tc.code || resp.Error.Message != tc.message {
				t.Fatalf("响应 = %+v, want %d %q", resp.Error, tc.code, tc.message)
			}
		})
	}
	// 正常路由仍可用，证明错误分支没有吞掉合法调用。
	resp := f.rpc(t, toolsTokenA, callToolBody(20, "alpha-echo", `{"msg":"hi"}`), hdr)
	if resp.Error != nil {
		t.Fatalf("alpha-echo 不应报错: %+v", resp.Error)
	}
	if !strings.Contains(string(resp.Result), "echo:hi") {
		t.Fatalf("alpha-echo 结果 = %s, want 含 echo:hi", resp.Result)
	}
	// §8.9/carry-forward：连接失败只给固定文案，不泄漏上游 URL 或响应体。
	rec := f.post(t, toolsTokenA, callToolBody(21, "delta-echo", `{}`), hdr)
	if strings.Contains(rec.Body.String(), badURL) || strings.Contains(rec.Body.String(), "127.0.0.1") {
		t.Fatalf("-32603 泄漏了上游地址: %q", rec.Body.String())
	}
}

// TestListToolsScopeRecomputedEachRequest 断言同一会话内撤销授权立即生效，范围不冻结在建连时。
func TestListToolsScopeRecomputedEachRequest(t *testing.T) {
	alpha := startToolsUpstream(t, []string{"echo"}, 0, nil)
	beta := startToolsUpstream(t, []string{"ping"}, 0, nil)
	f := newToolsFixture(t,
		toolsServerSpec{name: "alpha", url: alpha},
		toolsServerSpec{name: "beta", url: beta})
	id := f.initialize(t, toolsTokenA)
	hdr := map[string]string{toolsSessionHdr: id}

	res := decodeListTools(t, f.rpc(t, toolsTokenA, toolsListBody, hdr))
	if got := toolNames(t, res); !slices.Equal(got, []string{"alpha-echo", "beta-ping"}) {
		t.Fatalf("建连时 tools = %v, want 两台", got)
	}
	f.grant(t, toolsTokenA, map[string]string{"alpha": "[]"})
	res = decodeListTools(t, f.rpc(t, toolsTokenA, toolsListID3Body, hdr))
	if got := toolNames(t, res); !slices.Equal(got, []string{"alpha-echo"}) {
		t.Fatalf("撤销后 tools = %v, want [alpha-echo]（范围必须逐请求现算）", got)
	}
}

// TestStreamablePathNarrowing 断言会话在 /mcp 建立后，发往 /mcp/{name} 的请求只按该服务器范围聚合/路由。
func TestStreamablePathNarrowing(t *testing.T) {
	alpha := startToolsUpstream(t, []string{"echo"}, 0, nil)
	beta := startToolsUpstream(t, []string{"ping"}, 0, nil)
	f := newToolsFixture(t,
		toolsServerSpec{name: "alpha", url: alpha},
		toolsServerSpec{name: "beta", url: beta})
	id := f.initialize(t, toolsTokenA)
	hdr := map[string]string{toolsSessionHdr: id}

	res := decodeListTools(t, f.rpcTo(t, "/mcp/alpha", toolsTokenA, toolsListBody, hdr))
	if got := toolNames(t, res); !slices.Equal(got, []string{"alpha-echo"}) {
		t.Fatalf("/mcp/alpha tools = %v, want [alpha-echo]", got)
	}
	resp := f.rpcTo(t, "/mcp/alpha", toolsTokenA, callToolBody(3, "beta-ping", `{}`), hdr)
	if resp.Error == nil || resp.Error.Code != -32602 ||
		resp.Error.Message != "tool 'beta-ping' is not available to this key" {
		t.Fatalf("/mcp/alpha 调 beta-ping = %+v, want -32602 未授权", resp.Error)
	}
	// 同一会话回到聚合端点仍应看到全部授权服务器（收窄只作用于当次请求）。
	res = decodeListTools(t, f.rpc(t, toolsTokenA, toolsListID3Body, hdr))
	if got := toolNames(t, res); !slices.Equal(got, []string{"alpha-echo", "beta-ping"}) {
		t.Fatalf("/mcp tools = %v, want 两台（收窄不得粘在会话上）", got)
	}
}

// TestStreamableQueryNarrowing 断言 ?servers= 与 x-mcp-servers 逐请求收窄 tools/list、tools/call。
func TestStreamableQueryNarrowing(t *testing.T) {
	alpha := startToolsUpstream(t, []string{"echo"}, 0, nil)
	beta := startToolsUpstream(t, []string{"ping"}, 0, nil)
	f := newToolsFixture(t,
		toolsServerSpec{name: "alpha", url: alpha},
		toolsServerSpec{name: "beta", url: beta})
	id := f.initialize(t, toolsTokenA)
	hdr := map[string]string{toolsSessionHdr: id}

	res := decodeListTools(t, f.rpcTo(t, "/mcp?servers=beta", toolsTokenA, toolsListBody, hdr))
	if got := toolNames(t, res); !slices.Equal(got, []string{"beta-ping"}) {
		t.Fatalf("?servers=beta tools = %v, want [beta-ping]", got)
	}
	resp := f.rpcTo(t, "/mcp?servers=beta", toolsTokenA, callToolBody(3, "alpha-echo", `{}`), hdr)
	if resp.Error == nil || resp.Error.Code != -32602 ||
		resp.Error.Message != "tool 'alpha-echo' is not available to this key" {
		t.Fatalf("?servers=beta 调 alpha-echo = %+v, want -32602 未授权", resp.Error)
	}
	res = decodeListTools(t, f.rpc(t, toolsTokenA, toolsListID3Body,
		map[string]string{toolsSessionHdr: id, "x-mcp-servers": "alpha"}))
	if got := toolNames(t, res); !slices.Equal(got, []string{"alpha-echo"}) {
		t.Fatalf("x-mcp-servers=alpha tools = %v, want [alpha-echo]", got)
	}
	// §8.8 取其一（query 优先）：两者同时给出时不能把两条收窄求交成空范围。
	both := `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`
	res = decodeListTools(t, f.rpcTo(t, "/mcp?servers=beta", toolsTokenA, both,
		map[string]string{toolsSessionHdr: id, "x-mcp-servers": "alpha"}))
	if got := toolNames(t, res); !slices.Equal(got, []string{"beta-ping"}) {
		t.Fatalf("?servers=beta + x-mcp-servers: alpha tools = %v, want [beta-ping]", got)
	}
}

// TestClientCannotForgeScopeHeader 断言客户端伪造内部收窄头不能扩大本次范围。
func TestClientCannotForgeScopeHeader(t *testing.T) {
	alpha, seen := startToolsUpstreamCapturing(t, []string{"echo"})
	beta := startToolsUpstream(t, []string{"ping"}, 0, nil)
	f := newToolsFixture(t,
		toolsServerSpec{name: "alpha", url: alpha},
		toolsServerSpec{name: "beta", url: beta})
	id := f.initialize(t, toolsTokenA)
	forged := strconv.FormatUint(uint64(f.servers["alpha"].ID), 10) + "," +
		strconv.FormatUint(uint64(f.servers["beta"].ID), 10)
	hdr := map[string]string{
		toolsSessionHdr:      id,
		"X-AIGate-MCP-Scope": forged,
	}

	res := decodeListTools(t, f.rpcTo(t, "/mcp/alpha", toolsTokenA, toolsListBody, hdr))
	if got := toolNames(t, res); !slices.Equal(got, []string{"alpha-echo"}) {
		t.Fatalf("伪造头后 /mcp/alpha tools = %v, want [alpha-echo]", got)
	}
	resp := f.rpcTo(t, "/mcp/alpha", toolsTokenA, callToolBody(3, "beta-ping", `{}`), hdr)
	if resp.Error == nil || resp.Error.Code != -32602 ||
		resp.Error.Message != "tool 'beta-ping' is not available to this key" {
		t.Fatalf("伪造头后调 beta-ping = %+v, want -32602 未授权", resp.Error)
	}
	// 内部头只服务于入站 SDK handler，不得随 connectUpstream / authTransport 转发到上游。
	if got := seen(); len(got) == 0 {
		t.Fatal("上游未收到任何请求，无法验证内部头未外传")
	} else {
		for _, value := range got {
			if value != "" {
				t.Fatalf("上游请求带上了内部收窄头: %q", value)
			}
		}
	}
}

// TestCallToolPassesIsError 断言上游 IsError=true 原样透传且 JSON-RPC 层仍是成功响应。
func TestCallToolPassesIsError(t *testing.T) {
	up := startToolsUpstream(t, []string{"echo", "boom"}, 0, map[string]bool{"boom": true})
	f := newToolsFixture(t, toolsServerSpec{name: "alpha", url: up})
	id := f.initialize(t, toolsTokenA)
	hdr := map[string]string{toolsSessionHdr: id}

	resp := f.rpc(t, toolsTokenA, callToolBody(2, "alpha-boom", `{"msg":"x"}`), hdr)
	if resp.Error != nil {
		t.Fatalf("IsError 属于结果级错误，不应返回 JSON-RPC error: %+v", resp.Error)
	}
	var res struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("decode tools/call result: %v", err)
	}
	if !res.IsError {
		t.Error("isError 应为 true")
	}
	if len(res.Content) != 1 || res.Content[0].Text != "boom:x" {
		t.Fatalf("content = %+v, want 上游原文 boom:x", res.Content)
	}
}

// TestSessionHijackRejected 断言 key B 不能拿 key A 的会话 id 发 tools/list。
func TestSessionHijackRejected(t *testing.T) {
	up := startToolsUpstream(t, []string{"echo"}, 0, nil)
	f := newToolsFixture(t, toolsServerSpec{name: "alpha", url: up})
	id := f.initialize(t, toolsTokenA)

	rec := f.post(t, toolsTokenB, toolsListBody, map[string]string{toolsSessionHdr: id})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%q)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "alpha-echo") {
		t.Error("403 响应不得携带 key A 的工具目录")
	}
	// 同 key 仍可用同一会话完成一次真实 tools/list。
	res := decodeListTools(t, f.rpc(t, toolsTokenA, toolsListBody, map[string]string{toolsSessionHdr: id}))
	if got := toolNames(t, res); !slices.Equal(got, []string{"alpha-echo"}) {
		t.Fatalf("tools = %v, want [alpha-echo]", got)
	}
}

// toolsSSESession 持有一条真实 SSE 建流及其后续事件读取器。
type toolsSSESession struct {
	id     string
	reader *bufio.Reader
}

func openToolsSSE(t *testing.T, base, token string, headers map[string]string) *toolsSSESession {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+"/mcp/sse", nil)
	if err != nil {
		t.Fatalf("new SSE GET: %v", err)
	}
	req.Header.Set("x-api-key", token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("SSE GET: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE GET status = %d", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	id := readToolsSSEEndpoint(t, reader)
	return &toolsSSESession{id: id, reader: reader}
}

func readToolsSSEEndpoint(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	for i := 0; i < 10; i++ {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE endpoint: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		data, ok := strings.CutPrefix(line, "data: ")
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

func (s *toolsSSESession) post(t *testing.T, base, token, body string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost,
		base+"/mcp/sse?sessionid="+url.QueryEscape(s.id), strings.NewReader(body))
	if err != nil {
		t.Fatalf("new SSE POST: %v", err)
	}
	req.Header.Set("x-api-key", token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("SSE POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// readMessage 读 SSE 流里的第一条 message 事件数据。
func (s *toolsSSESession) readMessage(t *testing.T) string {
	t.Helper()
	for i := 0; i < 40; i++ {
		line, err := s.reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE message: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if data, ok := strings.CutPrefix(line, "data: "); ok && strings.Contains(data, `"jsonrpc"`) {
			return data
		}
	}
	t.Fatal("SSE 流里没有 JSON-RPC message 事件")
	return ""
}

// TestSSEListToolsUsesSessionScope 断言 SSE 会话用建连时的范围聚合并拒绝越权范围。
func TestSSEListToolsUsesSessionScope(t *testing.T) {
	alpha := startToolsUpstream(t, []string{"echo"}, 0, nil)
	beta := startToolsUpstream(t, []string{"ping"}, 0, nil)
	f := newToolsFixture(t,
		toolsServerSpec{name: "alpha", url: alpha},
		toolsServerSpec{name: "beta", url: beta})
	server := httptest.NewServer(f.mux)
	t.Cleanup(server.Close)

	// 建流时按 x-mcp-servers 收窄到 alpha；同一把 key 的后续 POST 逐请求复核身份。
	ss := openToolsSSE(t, server.URL, toolsTokenA, map[string]string{"x-mcp-servers": "alpha"})

	if status := ss.post(t, server.URL, toolsTokenA, toolsInitBody); status != http.StatusAccepted {
		t.Fatalf("SSE initialize POST status = %d, want 202", status)
	}
	_ = ss.readMessage(t) // initialize 结果
	if status := ss.post(t, server.URL, toolsTokenA, toolsInitialized); status != http.StatusAccepted {
		t.Fatalf("SSE initialized POST status = %d, want 202", status)
	}
	if status := ss.post(t, server.URL, toolsTokenA, toolsListBody); status != http.StatusAccepted {
		t.Fatalf("SSE tools/list POST status = %d, want 202", status)
	}
	list := decodeRPC(t, ss.readMessage(t))
	res := decodeListTools(t, list)
	if got := toolNames(t, res); !slices.Equal(got, []string{"alpha-echo"}) {
		t.Fatalf("SSE tools = %v, want [alpha-echo]（不得带出被收窄掉的 beta）", got)
	}
	// 同一 SSE 会话的 tools/call 也服从建流时的收窄范围。
	if status := ss.post(t, server.URL, toolsTokenA, callToolBody(4, "beta-ping", `{}`)); status != http.StatusAccepted {
		t.Fatalf("SSE tools/call POST status = %d, want 202", status)
	}
	call := decodeRPC(t, ss.readMessage(t))
	if call.Error == nil || call.Error.Code != -32602 ||
		call.Error.Message != "tool 'beta-ping' is not available to this key" {
		t.Fatalf("SSE tools/call 结果 = %+v, want -32602 未授权", call.Error)
	}

	// 换 key 复用同一 SSE 会话发 tools/list：包装层必须先给 401。
	if status := ss.post(t, server.URL, toolsTokenB, toolsListID3Body); status != http.StatusUnauthorized {
		t.Fatalf("跨 key SSE POST status = %d, want 401", status)
	}
}

// TestSSERevokedGrantsDoNotExposeTools 断言 SSE 存活会话中途撤销全部授权后，
// 工具级授权与服务器范围都按当次授权重算，不因建流时冻结的范围放开工具（final review C1）。
func TestSSERevokedGrantsDoNotExposeTools(t *testing.T) {
	alpha := startToolsUpstream(t, []string{"echo", "secret"}, 0, nil)
	f := newToolsFixture(t, toolsServerSpec{name: "alpha", url: alpha})
	f.grant(t, toolsTokenA, map[string]string{"alpha": `["echo"]`})
	server := httptest.NewServer(f.mux)
	t.Cleanup(server.Close)
	ss := openToolsSSE(t, server.URL, toolsTokenA, nil)

	if status := ss.post(t, server.URL, toolsTokenA, toolsInitBody); status != http.StatusAccepted {
		t.Fatalf("SSE initialize POST status = %d, want 202", status)
	}
	_ = ss.readMessage(t)
	if status := ss.post(t, server.URL, toolsTokenA, toolsInitialized); status != http.StatusAccepted {
		t.Fatalf("SSE initialized POST status = %d, want 202", status)
	}
	if status := ss.post(t, server.URL, toolsTokenA, toolsListBody); status != http.StatusAccepted {
		t.Fatalf("SSE tools/list POST status = %d, want 202", status)
	}
	res := decodeListTools(t, decodeRPC(t, ss.readMessage(t)))
	if got := toolNames(t, res); !slices.Equal(got, []string{"alpha-echo"}) {
		t.Fatalf("建流时 tools = %v, want [alpha-echo]", got)
	}

	// 会话仍存活，撤销该密钥的全部服务器授权。
	f.grant(t, toolsTokenA, map[string]string{})
	listAgain := `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`
	if status := ss.post(t, server.URL, toolsTokenA, listAgain); status != http.StatusAccepted {
		t.Fatalf("撤销后 SSE tools/list POST status = %d, want 202", status)
	}
	res = decodeListTools(t, decodeRPC(t, ss.readMessage(t)))
	if got := toolNames(t, res); len(got) != 0 {
		t.Fatalf("撤销后 tools = %v, want []（不得出现 alpha-echo / alpha-secret）", got)
	}

	for i, tool := range []string{"alpha-secret", "alpha-echo"} {
		body := callToolBody(4+i, tool, `{}`)
		if status := ss.post(t, server.URL, toolsTokenA, body); status != http.StatusAccepted {
			t.Fatalf("撤销后 SSE tools/call POST status = %d, want 202", status)
		}
		resp := decodeRPC(t, ss.readMessage(t))
		if resp.Error == nil || resp.Error.Code != -32602 ||
			resp.Error.Message != "tool '"+tool+"' is not available to this key" {
			t.Fatalf("撤销后调用 %s 的结果 = %+v, want -32602 未授权", tool, resp.Error)
		}
	}
}
