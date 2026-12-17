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

package userapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"aigate/internal/model"
)

// userKeyMCPGrantResp 是用户面密钥响应里 mcp_servers 的黑盒契约。
type userKeyMCPGrantResp struct {
	ServerID     uint     `json:"server_id"`
	Name         string   `json:"name"`
	Prefix       string   `json:"prefix"`
	AllowedTools []string `json:"allowed_tools"`
}

type userKeyMCPResp struct {
	ID         uint                  `json:"id"`
	MCPServers []userKeyMCPGrantResp `json:"mcp_servers"`
}

func assertUserKeyMCPGrants(t *testing.T, got, want []userKeyMCPGrantResp) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mcp_servers = %+v, want %+v", got, want)
	}
}

// seedKeyMCPServer 直接经 model 层造服务器：用户面夹具未装配 MCP 网关，管理面 MCP 路由不注册。
func seedKeyMCPServer(t *testing.T, store *model.Store, name, alias string) model.MCPServer {
	t.Helper()
	srv := model.MCPServer{
		Name:          name,
		Alias:         alias,
		Transport:     "http",
		URL:           "http://127.0.0.1:1/mcp",
		AuthMode:      "none",
		CustomHeaders: "{}",
		ToolAllowlist: "[]",
		ToolDenylist:  "[]",
		Enabled:       true,
	}
	if err := store.CreateMCPServer(context.Background(), &srv); err != nil {
		t.Fatalf("CreateMCPServer(%q): %v", name, err)
	}
	return srv
}

// keyMCPScopeFixture 造：管理员、普通用户、一个模型、一把管理员建的密钥、两台 MCP 服务器；
// 只把 alpha（工具 read）授权给那把种子密钥，即用户级上限。
type keyMCPScopeFixture struct {
	srv        *httptest.Server
	store      *model.Store
	adminToken string
	userToken  string
	userID     uint
	modelID    uint
	keyID      uint
	alpha      model.MCPServer
	beta       model.MCPServer
}

func newKeyMCPScopeFixture(t *testing.T) keyMCPScopeFixture {
	t.Helper()
	srv, store := newTestServer(t)
	_, adminToken := seedUser(t, store, "root", model.RoleAdmin, 0, true)
	uid, userToken := seedUser(t, store, "u1", model.RoleUser, 0, true)
	modelID := seedServiceModelViaAPI(t, srv, adminToken, "uk-mcp-m1")
	seed := seedAdminKeyForUser(t, srv, adminToken, uid, modelID)
	alpha := seedKeyMCPServer(t, store, "alpha", "al")
	beta := seedKeyMCPServer(t, store, "beta", "")
	if err := store.ReplaceKeyMCPServers(context.Background(), seed.ID, []model.APIKeyMCPServer{
		{MCPServerID: alpha.ID, AllowedTools: `["read"]`},
	}); err != nil {
		t.Fatalf("ReplaceKeyMCPServers: %v", err)
	}
	return keyMCPScopeFixture{
		srv: srv, store: store, adminToken: adminToken, userToken: userToken, userID: uid,
		modelID: modelID, keyID: seed.ID, alpha: alpha, beta: beta,
	}
}

func userKeyBody(f keyMCPScopeFixture, grants []map[string]any) map[string]any {
	return map[string]any{
		"name":        "self-key",
		"bindings":    []map[string]any{{"service_model_id": f.modelID}},
		"mcp_servers": grants,
	}
}

func wantAlphaGrant(f keyMCPScopeFixture) []userKeyMCPGrantResp {
	return []userKeyMCPGrantResp{{
		ServerID: f.alpha.ID, Name: "alpha", Prefix: "al", AllowedTools: []string{"read"},
	}}
}

// TestUserKeyScopeCeiling 覆盖用户面自建密钥不能自授上限外的服务器或工具（403）。
func TestUserKeyScopeCeiling(t *testing.T) {
	f := newKeyMCPScopeFixture(t)
	cases := []struct {
		name   string
		grants []map[string]any
		want   string
	}{
		{"ungranted server", []map[string]any{{"server_id": f.beta.ID}}, "mcp server not available for this user"},
		{"unknown server", []map[string]any{{"server_id": uint(999999)}}, "mcp server not available for this user"},
		{"tool outside union", []map[string]any{
			{"server_id": f.alpha.ID, "allowed_tools": []string{"read", "write"}},
		}, "mcp tool not available for this user"},
		{"empty allowed tools widens scope", []map[string]any{
			{"server_id": f.alpha.ID},
		}, "mcp tool not available for this user"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := doRequest(t, f.srv, http.MethodPost, "/api/user/keys", f.userToken,
				userKeyBody(f, tc.grants))
			assertStatus(t, status, http.StatusForbidden, body)
			if got := mustDecode[errBodyResp](t, body).Error.Message; got != tc.want {
				t.Fatalf("error = %q, want %q", got, tc.want)
			}
		})
	}

	// 被拒后没有新密钥落库。
	status, body := doRequest(t, f.srv, http.MethodGet, "/api/user/keys", f.userToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[userKeyListResp](t, body); len(got.Keys) != 1 {
		t.Fatalf("key list = %+v, want only the seeded key", got.Keys)
	}

	// 上限内的授权可创建，且响应带回完整的 server_id/name/prefix/allowed_tools。
	status, body = doRequest(t, f.srv, http.MethodPost, "/api/user/keys", f.userToken,
		userKeyBody(f, []map[string]any{{"server_id": f.alpha.ID, "allowed_tools": []string{"read"}}}))
	assertStatus(t, status, http.StatusCreated, body)
	assertUserKeyMCPGrants(t, mustDecode[userKeyMCPResp](t, body).MCPServers, wantAlphaGrant(f))
}

// TestUserKeysReadOnly 覆盖用户面列表/详情只读回显 mcp_servers，且不会被越权更新扩大。
func TestUserKeysReadOnly(t *testing.T) {
	f := newKeyMCPScopeFixture(t)
	want := wantAlphaGrant(f)
	detailPath := "/api/user/keys/" + itoa(f.keyID)

	status, body := doRequest(t, f.srv, http.MethodGet, "/api/user/keys", f.userToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	list := mustDecode[struct {
		Keys []userKeyMCPResp `json:"keys"`
	}](t, body)
	if len(list.Keys) != 1 {
		t.Fatalf("key list = %+v, want 1 entry", list.Keys)
	}
	assertUserKeyMCPGrants(t, list.Keys[0].MCPServers, want)

	status, body = doRequest(t, f.srv, http.MethodGet, detailPath, f.userToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	assertUserKeyMCPGrants(t, mustDecode[userKeyMCPResp](t, body).MCPServers, want)

	// 越权更新被拒，且已落库的授权不变。
	status, body = doRequest(t, f.srv, http.MethodPut, detailPath, f.userToken, map[string]any{
		"mcp_servers": []map[string]any{{"server_id": f.beta.ID}},
	})
	assertStatus(t, status, http.StatusForbidden, body)
	if got := mustDecode[errBodyResp](t, body).Error.Message; got != "mcp server not available for this user" {
		t.Fatalf("error = %q, want mcp server not available for this user", got)
	}
	status, body = doRequest(t, f.srv, http.MethodGet, detailPath, f.userToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	assertUserKeyMCPGrants(t, mustDecode[userKeyMCPResp](t, body).MCPServers, want)

	// 上限内的更新走全量替换，响应同样带授权视图。
	status, body = doRequest(t, f.srv, http.MethodPut, detailPath, f.userToken, map[string]any{
		"mcp_servers": []map[string]any{{"server_id": f.alpha.ID, "allowed_tools": []string{"read"}}},
	})
	assertStatus(t, status, http.StatusOK, body)
	assertUserKeyMCPGrants(t, mustDecode[userKeyMCPResp](t, body).MCPServers, want)
}

// TestUserKeyMCPGrantScopeUnion 覆盖多把已有密钥的服务器/工具并集与「不限工具」上限。
func TestUserKeyMCPGrantScopeUnion(t *testing.T) {
	f := newKeyMCPScopeFixture(t)
	setUserKeyLimit(t, f.srv, f.adminToken, 0)
	second := seedAdminKeyForUser(t, f.srv, f.adminToken, f.userID, f.modelID)
	if err := f.store.ReplaceKeyMCPServers(context.Background(), second.ID, []model.APIKeyMCPServer{
		{MCPServerID: f.alpha.ID, AllowedTools: `["write"]`},
		{MCPServerID: f.beta.ID}, // 空 = 该服务器全部工具
	}); err != nil {
		t.Fatalf("ReplaceKeyMCPServers: %v", err)
	}

	cases := []struct {
		name   string
		grants []map[string]any
		want   int
	}{
		{"union of tools", []map[string]any{
			{"server_id": f.alpha.ID, "allowed_tools": []string{"read", "write"}},
		}, http.StatusCreated},
		{"unrestricted server accepts any tool", []map[string]any{
			{"server_id": f.beta.ID, "allowed_tools": []string{"whatever"}},
		}, http.StatusCreated},
		{"unrestricted server accepts empty tools", []map[string]any{
			{"server_id": f.beta.ID},
		}, http.StatusCreated},
		{"tool outside union", []map[string]any{
			{"server_id": f.alpha.ID, "allowed_tools": []string{"issues"}},
		}, http.StatusForbidden},
		{"empty tools widens restricted server", []map[string]any{
			{"server_id": f.alpha.ID},
		}, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := doRequest(t, f.srv, http.MethodPost, "/api/user/keys", f.userToken,
				userKeyBody(f, tc.grants))
			assertStatus(t, status, tc.want, body)
		})
	}
}

// TestUserKeyUpdateScopeRejectsWithoutPartialWrite 覆盖「bindings + 越权 mcp_servers」组合请求：
// 403 时既有绑定与授权都不得被替换（范围校验必须先于任何 Replace*）。
func TestUserKeyUpdateScopeRejectsWithoutPartialWrite(t *testing.T) {
	f := newKeyMCPScopeFixture(t)
	// 第二把已有密钥绑定 m2，使 m2 落在用户的模型范围内，bindings 更新本身合法。
	model2 := seedServiceModelViaAPI(t, f.srv, f.adminToken, "uk-mcp-m2")
	seedAdminKeyForUser(t, f.srv, f.adminToken, f.userID, model2)
	detail := "/api/user/keys/" + itoa(f.keyID)

	status, body := doRequest(t, f.srv, http.MethodGet, detail, f.userToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	before := mustDecode[userKeyResp](t, body)
	if len(before.Bindings) != 1 || before.Bindings[0].ServiceModelID != f.modelID {
		t.Fatalf("before bindings = %+v, want a single downstream binding on %d", before.Bindings, f.modelID)
	}

	status, body = doRequest(t, f.srv, http.MethodPut, detail, f.userToken, map[string]any{
		"bindings":    []map[string]any{{"service_model_id": model2}},
		"mcp_servers": []map[string]any{{"server_id": f.beta.ID}},
	})
	assertStatus(t, status, http.StatusForbidden, body)
	if got := mustDecode[errBodyResp](t, body).Error.Message; got != "mcp server not available for this user" {
		t.Fatalf("error = %q, want mcp server not available for this user", got)
	}

	status, body = doRequest(t, f.srv, http.MethodGet, detail, f.userToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	after := mustDecode[userKeyResp](t, body)
	if !reflect.DeepEqual(after.Bindings, before.Bindings) {
		t.Fatalf("bindings after 403 = %+v, want unchanged %+v", after.Bindings, before.Bindings)
	}
	assertUserKeyMCPGrants(t, mustDecode[userKeyMCPResp](t, body).MCPServers, wantAlphaGrant(f))
}

// TestUserKeyRejectsAllModelsBinding 覆盖自助接口不接受 service_model_id = 0：
// POST 与 PUT 都返回 403 + model not available for this user，且 PUT 不产生半更新。
func TestUserKeyRejectsAllModelsBinding(t *testing.T) {
	f := newKeyMCPScopeFixture(t)
	allModels := []map[string]any{{"service_model_id": 0}}

	status, body := doRequest(t, f.srv, http.MethodPost, "/api/user/keys", f.userToken,
		map[string]any{"name": "self-wildcard", "bindings": allModels})
	assertStatus(t, status, http.StatusForbidden, body)
	if got := mustDecode[errBodyResp](t, body).Error.Message; got != "model not available for this user" {
		t.Fatalf("error = %q, want model not available for this user", got)
	}

	// 被拒后没有新密钥落库。
	status, body = doRequest(t, f.srv, http.MethodGet, "/api/user/keys", f.userToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	if got := mustDecode[userKeyListResp](t, body); len(got.Keys) != 1 {
		t.Fatalf("key list = %+v, want only the seeded key", got.Keys)
	}

	detail := "/api/user/keys/" + itoa(f.keyID)
	status, body = doRequest(t, f.srv, http.MethodGet, detail, f.userToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	before := mustDecode[userKeyResp](t, body)

	status, body = doRequest(t, f.srv, http.MethodPut, detail, f.userToken, map[string]any{
		"name":     "renamed",
		"bindings": allModels,
	})
	assertStatus(t, status, http.StatusForbidden, body)
	if got := mustDecode[errBodyResp](t, body).Error.Message; got != "model not available for this user" {
		t.Fatalf("error = %q, want model not available for this user", got)
	}

	status, body = doRequest(t, f.srv, http.MethodGet, detail, f.userToken, nil)
	assertStatus(t, status, http.StatusOK, body)
	after := mustDecode[userKeyResp](t, body)
	if !reflect.DeepEqual(before.Bindings, after.Bindings) {
		t.Fatalf("bindings after 403 = %+v, want unchanged %+v", after.Bindings, before.Bindings)
	}
	if after.Name != before.Name {
		t.Fatalf("name after 403 = %q, want unchanged %q", after.Name, before.Name)
	}
}
