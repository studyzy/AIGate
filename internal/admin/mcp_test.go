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
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"aigate/internal/admin"
	"aigate/internal/billing"
	"aigate/internal/mcp"
	"aigate/internal/model"
	"aigate/internal/provider"
)

// 响应结构（仅测试使用）：黑盒断言 JSON 契约，不依赖 dto 的 Go 类型。
type mcpServerResp struct {
	ID             uint              `json:"id"`
	Name           string            `json:"name"`
	Alias          string            `json:"alias"`
	Prefix         string            `json:"prefix"`
	Description    string            `json:"description"`
	Transport      string            `json:"transport"`
	URL            string            `json:"url"`
	AuthMode       string            `json:"auth_mode"`
	CredentialID   uint              `json:"credential_id"`
	CustomHeaders  map[string]string `json:"custom_headers"`
	ToolAllowlist  []string          `json:"tool_allowlist"`
	ToolDenylist   []string          `json:"tool_denylist"`
	TimeoutSeconds int               `json:"timeout_seconds"`
	Enabled        bool              `json:"enabled"`
	CreatedAt      string            `json:"created_at"`
	UpdatedAt      string            `json:"updated_at"`
}

type mcpToolPreviewResp struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type mcpConnectionTestResp struct {
	OK            bool                 `json:"ok"`
	LatencyMS     int64                `json:"latency_ms"`
	ServerName    string               `json:"server_name"`
	ServerVersion string               `json:"server_version"`
	ToolCount     int                  `json:"tool_count"`
	ToolsPreview  []mcpToolPreviewResp `json:"tools_preview"`
	ErrorKind     string               `json:"error_kind"`
	Message       string               `json:"message"`
}

type mcpToolResp struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Allowed     bool   `json:"allowed"`
}

// mcpFixture 是装配了 MCP 网关的管理面夹具（未装配网关时 MCP 管理路由保持 404）。
type mcpFixture struct {
	srv   *httptest.Server
	store *model.Store
	token string
	gw    *mcp.Gateway
}

func newMCPFixture(t *testing.T) mcpFixture {
	t.Helper()
	store := newTestStore(t)
	src := billing.NewStoreSource(store)
	gw := mcp.NewGateway(store)
	mux := http.NewServeMux()
	admin.Register(mux, store, src, nil, gw, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	_, token := seedAdmin(t, store)
	return mcpFixture{srv: srv, store: store, token: token, gw: gw}
}

// startMCPUpstream 用同一 SDK 起一台真实的 Streamable HTTP MCP 上游并注册工具。
// 回环 httptest 接收端需要放行私网上游（全局开关，不 t.Parallel）。
func startMCPUpstream(t *testing.T, names ...string) string {
	t.Helper()
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })
	s := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "admin-mock-upstream", Version: "v1.2.3"}, nil)
	for _, name := range names {
		mcpsdk.AddTool(s, &mcpsdk.Tool{Name: name, Description: "desc-" + name},
			func(_ context.Context, _ *mcpsdk.CallToolRequest, _ struct{}) (*mcpsdk.CallToolResult, any, error) {
				return &mcpsdk.CallToolResult{}, nil, nil
			})
	}
	handler := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return s }, nil)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL
}

// createMCPServer 经管理面创建 MCP 服务器并断言 201。
func createMCPServer(t *testing.T, f mcpFixture, body map[string]any) mcpServerResp {
	t.Helper()
	status, raw := doRequest(t, f.srv, http.MethodPost, "/admin/mcp/servers", f.token, body)
	assertStatus(t, status, http.StatusCreated, raw)
	return mustDecode[mcpServerResp](t, raw)
}

// TestMCPServerCRUD 覆盖创建、列表、详情、局部更新与删除。
func TestMCPServerCRUD(t *testing.T) {
	f := newMCPFixture(t)
	created := createMCPServer(t, f, map[string]any{
		"name":            "git",
		"description":     "git tools",
		"url":             "http://127.0.0.1:1/mcp",
		"transport":       "http",
		"timeout_seconds": 30,
		"enabled":         false,
	})
	if created.ID == 0 || created.Name != "git" || created.Prefix != "git" {
		t.Fatalf("created = %+v, want id>0 name/prefix=git", created)
	}
	if created.Enabled {
		t.Errorf("enabled = true, want false (创建即停用须补一次定向更新)")
	}
	if created.TimeoutSeconds != 30 || created.Transport != "http" || created.AuthMode != "none" {
		t.Errorf("created defaults/fields = %+v", created)
	}
	if created.ToolAllowlist == nil || created.ToolDenylist == nil || created.CustomHeaders == nil {
		t.Errorf("list/header fields must be empty collections, not null: %+v", created)
	}

	status, raw := doRequest(t, f.srv, http.MethodGet, "/admin/mcp/servers", f.token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	list := mustDecode[struct {
		MCPServers []mcpServerResp `json:"mcp_servers"`
	}](t, raw)
	if len(list.MCPServers) != 1 || list.MCPServers[0].ID != created.ID {
		t.Fatalf("list = %+v, want the created server only", list)
	}

	path := "/admin/mcp/servers/" + itoa(created.ID)
	status, raw = doRequest(t, f.srv, http.MethodGet, path, f.token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[mcpServerResp](t, raw); got.ID != created.ID || got.Prefix != "git" {
		t.Fatalf("detail = %+v", got)
	}

	status, raw = doRequest(t, f.srv, http.MethodPut, path, f.token, map[string]any{
		"alias": "gh", "description": "renamed", "enabled": true,
	})
	assertStatus(t, status, http.StatusOK, raw)
	updated := mustDecode[mcpServerResp](t, raw)
	if updated.Prefix != "gh" || updated.Alias != "gh" || updated.Description != "renamed" || !updated.Enabled {
		t.Fatalf("updated = %+v, want prefix=gh, enabled=true", updated)
	}

	status, raw = doRequest(t, f.srv, http.MethodDelete, path, f.token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if !mustDecode[okResp](t, raw).OK {
		t.Fatalf("delete body = %s, want ok=true", raw)
	}
	status, raw = doRequest(t, f.srv, http.MethodGet, path, f.token, nil)
	assertStatus(t, status, http.StatusNotFound, raw)
}

// TestMCPServerValidation 断言非法前缀/保留字/凭据缺 id 都得到 400 与英文错误文案。
func TestMCPServerValidation(t *testing.T) {
	f := newMCPFixture(t)
	cases := []struct {
		name string
		body map[string]any
		want string
	}{
		{
			name: "invalid name",
			body: map[string]any{"name": "git-hub", "url": "http://127.0.0.1:1/mcp"},
			want: "prefix must match ^[A-Za-z0-9][A-Za-z0-9_.]{0,63}$ (hyphen is the tool-name separator)",
		},
		{
			name: "reserved alias",
			body: map[string]any{"name": "git", "alias": "enabled", "url": "http://127.0.0.1:1/mcp"},
			want: `prefix "enabled" is a reserved route word`,
		},
		{
			name: "credential mode without id",
			body: map[string]any{"name": "git", "auth_mode": "credential", "url": "http://127.0.0.1:1/mcp"},
			want: "credential id is required when auth mode is credential",
		},
		{
			name: "empty name",
			body: map[string]any{"url": "http://127.0.0.1:1/mcp"},
			want: "mcp server name is required",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := doRequest(t, f.srv, http.MethodPost, "/admin/mcp/servers", f.token, tc.body)
			assertStatus(t, status, http.StatusBadRequest, raw)
			if got := decodeError(t, raw).Error.Message; got != tc.want {
				t.Errorf("error message = %q, want %q", got, tc.want)
			}
		})
	}
	// 非法路径 id 也走统一 400 错误体。
	status, raw := doRequest(t, f.srv, http.MethodGet, "/admin/mcp/servers/nope", f.token, nil)
	assertStatus(t, status, http.StatusBadRequest, raw)
	if got := decodeError(t, raw).Error.Message; got != "invalid mcp server id" {
		t.Errorf("error message = %q", got)
	}
}

// TestMCPServerTestConnection 断言未保存表单/已保存服务器的 initialize + tools/list 探测，
// 以及上游不可达时 200 + ok=false + error_kind。
func TestMCPServerTestConnection(t *testing.T) {
	f := newMCPFixture(t)
	url := startMCPUpstream(t, "echo", "slow")

	status, raw := doRequest(t, f.srv, http.MethodPost, "/admin/mcp/servers/test", f.token, map[string]any{
		"name": "probe", "transport": "http", "url": url,
	})
	assertStatus(t, status, http.StatusOK, raw)
	probe := mustDecode[mcpConnectionTestResp](t, raw)
	if !probe.OK || probe.ToolCount != 2 || len(probe.ToolsPreview) != 2 {
		t.Fatalf("unsaved form probe = %+v, want ok=true tool_count=2 preview=2", probe)
	}
	if probe.ServerName != "admin-mock-upstream" || probe.ServerVersion != "v1.2.3" {
		t.Errorf("server name/version = %q/%q", probe.ServerName, probe.ServerVersion)
	}
	if probe.ToolsPreview[0].Name != "echo" || probe.ToolsPreview[1].Name != "slow" {
		t.Errorf("tools_preview = %+v", probe.ToolsPreview)
	}

	created := createMCPServer(t, f, map[string]any{"name": "saved", "url": url})
	status, raw = doRequest(t, f.srv, http.MethodPost,
		"/admin/mcp/servers/"+itoa(created.ID)+"/test", f.token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[mcpConnectionTestResp](t, raw); !got.OK || got.ToolCount != 2 {
		t.Fatalf("saved server probe = %+v", got)
	}

	// 上游不可达：探测失败仍以 200 返回，失败信息在 ok / error_kind / message。
	status, raw = doRequest(t, f.srv, http.MethodPost, "/admin/mcp/servers/test", f.token, map[string]any{
		"name": "unreachable", "transport": "http", "url": "http://127.0.0.1:1/mcp",
	})
	assertStatus(t, status, http.StatusOK, raw)
	failure := mustDecode[mcpConnectionTestResp](t, raw)
	if failure.OK || failure.ErrorKind == "" || failure.Message == "" {
		t.Fatalf("unreachable probe = %+v, want ok=false with error_kind/message", failure)
	}

	// 只有 404（服务器不存在）/400（id 非法）走统一错误体。
	status, raw = doRequest(t, f.srv, http.MethodPost, "/admin/mcp/servers/9999/test", f.token, nil)
	assertStatus(t, status, http.StatusNotFound, raw)
	status, raw = doRequest(t, f.srv, http.MethodPost, "/admin/mcp/servers/nope/test", f.token, nil)
	assertStatus(t, status, http.StatusBadRequest, raw)
}

// TestMCPServerToolsCatalog 断言完整目录（含被过滤掉的）并标 allowed。
func TestMCPServerToolsCatalog(t *testing.T) {
	f := newMCPFixture(t)
	url := startMCPUpstream(t, "echo", "slow")
	created := createMCPServer(t, f, map[string]any{
		"name": "git", "url": url, "tool_denylist": []string{"slow"},
	})
	status, raw := doRequest(t, f.srv, http.MethodGet,
		"/admin/mcp/servers/"+itoa(created.ID)+"/tools", f.token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	catalog := mustDecode[struct {
		Tools []mcpToolResp `json:"tools"`
	}](t, raw)
	if len(catalog.Tools) != 2 {
		t.Fatalf("tools = %+v, want the full 2-tool catalog", catalog.Tools)
	}
	if catalog.Tools[0].Name != "echo" || !catalog.Tools[0].Allowed ||
		catalog.Tools[0].Description != "desc-echo" {
		t.Errorf("echo tool = %+v, want allowed=true with description", catalog.Tools[0])
	}
	if catalog.Tools[1].Name != "slow" || catalog.Tools[1].Allowed {
		t.Errorf("slow tool = %+v, want allowed=false (denylist)", catalog.Tools[1])
	}
}

// TestDeleteReferencedCredential 断言被 MCP 服务器引用的凭据删除得 409 且文案逐字匹配，
// 并且 MCP 服务器响应不回显凭据明文。
func TestDeleteReferencedCredential(t *testing.T) {
	f := newMCPFixture(t)
	const secret = "sk-mcp-upstream-secret"
	cred := createCredential(t, f.srv, f.token, "mcp-cred",
		[]map[string]any{headerSecret("Authorization", "Bearer "+secret)}, nil)
	created := createMCPServer(t, f, map[string]any{
		"name": "git", "url": "http://127.0.0.1:1/mcp",
		"auth_mode": "credential", "credential_id": cred.ID,
	})
	if created.CredentialID != cred.ID {
		t.Fatalf("credential_id = %d, want %d", created.CredentialID, cred.ID)
	}
	status, raw := doRequest(t, f.srv, http.MethodGet, "/admin/mcp/servers/"+itoa(created.ID), f.token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if strings.Contains(string(raw), secret) {
		t.Fatalf("mcp server response leaked credential plaintext: %s", raw)
	}

	credPath := "/admin/credentials/" + itoa(cred.ID)
	status, raw = doRequest(t, f.srv, http.MethodDelete, credPath, f.token, nil)
	assertStatus(t, status, http.StatusConflict, raw)
	const want = "credential is referenced by 1 mcp server(s); detach them before deleting"
	if got := decodeError(t, raw).Error.Message; got != want {
		t.Fatalf("error message = %q, want %q", got, want)
	}

	status, raw = doRequest(t, f.srv, http.MethodDelete, "/admin/mcp/servers/"+itoa(created.ID), f.token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	status, raw = doRequest(t, f.srv, http.MethodDelete, credPath, f.token, nil)
	assertStatus(t, status, http.StatusOK, raw)
}

// TestAdminWriteReloadsRegistry 断言每个管理面写操作都同步重载注册表（Version 递增）。
func TestAdminWriteReloadsRegistry(t *testing.T) {
	f := newMCPFixture(t)
	before := f.gw.Registry().Version()
	created := createMCPServer(t, f, map[string]any{
		"name": "git", "url": "http://127.0.0.1:1/mcp", "enabled": false,
	})
	afterCreate := f.gw.Registry().Version()
	if afterCreate <= before {
		t.Fatalf("registry version after create = %d, want > %d", afterCreate, before)
	}
	path := "/admin/mcp/servers/" + itoa(created.ID)
	status, raw := doRequest(t, f.srv, http.MethodPut, path, f.token, map[string]any{"enabled": true})
	assertStatus(t, status, http.StatusOK, raw)
	afterUpdate := f.gw.Registry().Version()
	if afterUpdate <= afterCreate {
		t.Fatalf("registry version after update = %d, want > %d", afterUpdate, afterCreate)
	}
	status, raw = doRequest(t, f.srv, http.MethodDelete, path, f.token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if after := f.gw.Registry().Version(); after <= afterUpdate {
		t.Errorf("registry version after delete = %d, want > %d", after, afterUpdate)
	}
}

// TestMCPServerListFilters 断言 enabled 过滤与关键字检索。
func TestMCPServerListFilters(t *testing.T) {
	f := newMCPFixture(t)
	createMCPServer(t, f, map[string]any{"name": "git", "description": "code search"})
	createMCPServer(t, f, map[string]any{"name": "docs", "enabled": false})

	cases := []struct {
		path string
		want int
	}{
		{path: "/admin/mcp/servers", want: 2},
		{path: "/admin/mcp/servers?enabled=true", want: 1},
		{path: "/admin/mcp/servers?enabled=false", want: 1},
		{path: "/admin/mcp/servers?keyword=code", want: 1},
		{path: "/admin/mcp/servers?keyword=DOCS", want: 1},
		{path: "/admin/mcp/servers?keyword=missing", want: 0},
	}
	for _, tc := range cases {
		status, raw := doRequest(t, f.srv, http.MethodGet, tc.path, f.token, nil)
		assertStatus(t, status, http.StatusOK, raw)
		got := mustDecode[struct {
			MCPServers []mcpServerResp `json:"mcp_servers"`
		}](t, raw)
		if len(got.MCPServers) != tc.want {
			t.Errorf("%s: servers = %d, want %d", tc.path, len(got.MCPServers), tc.want)
		}
	}
	status, raw := doRequest(t, f.srv, http.MethodGet, "/admin/mcp/servers?enabled=maybe", f.token, nil)
	assertStatus(t, status, http.StatusBadRequest, raw)
}

// TestMCPServerTestConnectionCredentialFailure 断言凭据解析失败走统一 500 错误体，
// 且日志只含归类后的结构化字段、绝不回显上游 URL / 凭据明文 / 响应体。
func TestMCPServerTestConnectionCredentialFailure(t *testing.T) {
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	f := newMCPFixture(t)
	cred := createCredential(t, f.srv, f.token, "disabled-cred",
		[]map[string]any{headerSecret("Authorization", "Bearer sk-disabled")},
		map[string]any{"enabled": false})
	created := createMCPServer(t, f, map[string]any{
		"name": "git", "url": "http://127.0.0.1:1/mcp",
		"auth_mode": "credential", "credential_id": cred.ID,
	})
	status, raw := doRequest(t, f.srv, http.MethodPost,
		"/admin/mcp/servers/"+itoa(created.ID)+"/test", f.token, nil)
	assertStatus(t, status, http.StatusInternalServerError, raw)
	if got := decodeError(t, raw).Error.Message; got != "internal server error" {
		t.Errorf("error message = %q, want generic internal server error", got)
	}
	assertMCPLogsRedacted(t, &logs)
	if !strings.Contains(logs.String(), "outcome=unauthorized") {
		t.Errorf("log missing classified outcome: %s", logs.String())
	}

	// /tools 上游失败同样不得把原始错误链交给 writeInternalError 的 slog。
	status, raw = doRequest(t, f.srv, http.MethodGet,
		"/admin/mcp/servers/"+itoa(created.ID)+"/tools", f.token, nil)
	assertStatus(t, status, http.StatusInternalServerError, raw)
	if got := decodeError(t, raw).Error.Message; got != "internal server error" {
		t.Errorf("tools error message = %q, want generic internal server error", got)
	}
	assertMCPLogsRedacted(t, &logs)
}

// assertMCPLogsRedacted 断言管理面日志没有上游 URL、凭据明文、SDK 传输链或响应体片段。
func assertMCPLogsRedacted(t *testing.T, logs *bytes.Buffer) {
	t.Helper()
	out := logs.String()
	for _, leak := range []string{
		"http://127.0.0.1:1/mcp", "sk-disabled", "Bearer", `Post "`, "initialize", "rejected by transport",
	} {
		if strings.Contains(out, leak) {
			t.Errorf("log leaked %q: %s", leak, out)
		}
	}
}
