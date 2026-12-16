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

package model_test

import (
	"testing"
	"time"

	"aigate/internal/model"
)

// newMCPServer 构造一台字段齐全的 MCP 服务器（未入库）。
func newMCPServer(name string) *model.MCPServer {
	return &model.MCPServer{
		Name:           name,
		Transport:      "http",
		URL:            "https://mcp.example.test/mcp",
		AuthMode:       "none",
		CustomHeaders:  "{}",
		ToolAllowlist:  "[]",
		ToolDenylist:   "[]",
		TimeoutSeconds: 60,
		Enabled:        true,
	}
}

// mustCreateMCPServer 入库一台 MCP 服务器并返回实体（含回填的 ID 与 Prefix）。
func mustCreateMCPServer(t *testing.T, store *model.Store, name string) *model.MCPServer {
	t.Helper()
	srv := newMCPServer(name)
	if err := store.CreateMCPServer(testCtx(), srv); err != nil {
		t.Fatalf("CreateMCPServer(%q): %v", name, err)
	}
	return srv
}

// TestMCPServerCRUDAndPrefix 覆盖 MCP 服务器 CRUD、Prefix 计算与 Store 层校验。
func TestMCPServerCRUDAndPrefix(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()

	// 两台都不填 Alias 的服务器能并存，且 Prefix 各为 Name。
	github := mustCreateMCPServer(t, store, "github")
	jira := mustCreateMCPServer(t, store, "jira")
	if github.Prefix != "github" || jira.Prefix != "jira" {
		t.Fatalf("Prefix = (%q, %q), want (github, jira)", github.Prefix, jira.Prefix)
	}

	got, err := store.GetMCPServer(ctx, github.ID)
	if err != nil {
		t.Fatalf("GetMCPServer: %v", err)
	}
	if got.ID != github.ID || got.Name != "github" || got.Prefix != "github" || got.Alias != "" {
		t.Fatalf("GetMCPServer = %+v", got)
	}
	byName, err := store.GetMCPServerByName(ctx, "jira")
	if err != nil {
		t.Fatalf("GetMCPServerByName: %v", err)
	}
	if byName.ID != jira.ID || byName.Prefix != "jira" {
		t.Fatalf("GetMCPServerByName = %+v", byName)
	}
	all, err := store.ListMCPServers(ctx, false)
	if err != nil {
		t.Fatalf("ListMCPServers: %v", err)
	}
	if len(all) != 2 || all[0].ID != github.ID || all[1].ID != jira.ID {
		t.Fatalf("ListMCPServers(false) = %+v", all)
	}

	// 停用一台后 enabledOnly 只返回另一台。
	updated, err := store.UpdateMCPServer(ctx, jira.ID, map[string]any{"enabled": false})
	if err != nil {
		t.Fatalf("UpdateMCPServer(enabled): %v", err)
	}
	if updated.Enabled {
		t.Fatalf("UpdateMCPServer(enabled=false) = %+v", updated)
	}
	enabled, err := store.ListMCPServers(ctx, true)
	if err != nil {
		t.Fatalf("ListMCPServers(true): %v", err)
	}
	if len(enabled) != 1 || enabled[0].ID != github.ID {
		t.Fatalf("ListMCPServers(true) = %+v", enabled)
	}

	// 改 Name/Alias 时同步重算 Prefix。
	updated, err = store.UpdateMCPServer(ctx, github.ID, map[string]any{"alias": "hub"})
	if err != nil {
		t.Fatalf("UpdateMCPServer(alias): %v", err)
	}
	if updated.Prefix != "hub" {
		t.Fatalf("Prefix after alias update = %q, want hub", updated.Prefix)
	}
	updated, err = store.UpdateMCPServer(ctx, github.ID, map[string]any{"name": "github_v2", "alias": ""})
	if err != nil {
		t.Fatalf("UpdateMCPServer(name): %v", err)
	}
	if updated.Prefix != "github_v2" || updated.Name != "github_v2" {
		t.Fatalf("Prefix after name update = %+v", updated)
	}

	// Alias 与另一行的 Name 相同：Prefix 唯一索引冲突。
	dup := newMCPServer("other")
	dup.Alias = "jira"
	if err := store.CreateMCPServer(ctx, dup); !model.IsDuplicated(err) {
		t.Fatalf("CreateMCPServer(alias collides with another name) = %v, want duplicated", err)
	}

	// 前缀正则（拒绝 -）与路由保留字。
	for _, tc := range []struct{ name, alias string }{
		{name: "git-hub"},
		{name: "ok", alias: "enabled"},
		{name: "sse"},
		{name: "toolsets"},
	} {
		srv := newMCPServer(tc.name)
		srv.Alias = tc.alias
		if err := store.CreateMCPServer(ctx, srv); !model.IsValidationError(err) {
			t.Errorf("CreateMCPServer(name=%q, alias=%q) = %v, want validation error", tc.name, tc.alias, err)
		}
	}

	// credential 模式必须带凭据，其他模式不得带凭据。
	credless := newMCPServer("credless")
	credless.AuthMode = "credential"
	if err := store.CreateMCPServer(ctx, credless); !model.IsValidationError(err) {
		t.Errorf("CreateMCPServer(credential without id) = %v, want validation error", err)
	}
	withCred := newMCPServer("withcred")
	withCred.CredentialID = 7
	if err := store.CreateMCPServer(ctx, withCred); !model.IsValidationError(err) {
		t.Errorf("CreateMCPServer(none with credential id) = %v, want validation error", err)
	}

	// CustomHeaders 不得携带凭据类请求头（HTTP 头名大小写不敏感）。
	for i, raw := range []string{`{"authorization":"x"}`, `{"X-Api-Key":"x"}`} {
		srv := newMCPServer("hdr" + string(rune('a'+i)))
		srv.CustomHeaders = raw
		if err := store.CreateMCPServer(ctx, srv); !model.IsValidationError(err) {
			t.Errorf("CreateMCPServer(custom_headers=%s) = %v, want validation error", raw, err)
		}
	}
	invalidHeaders := newMCPServer("badhdr")
	invalidHeaders.CustomHeaders = `["not-an-object"]`
	if err := store.CreateMCPServer(ctx, invalidHeaders); !model.IsValidationError(err) {
		t.Errorf("CreateMCPServer(non-object custom_headers) = %v, want validation error", err)
	}

	if err := store.DeleteMCPServer(ctx, github.ID); err != nil {
		t.Fatalf("DeleteMCPServer: %v", err)
	}
	if _, err := store.GetMCPServer(ctx, github.ID); !model.IsNotFound(err) {
		t.Fatalf("GetMCPServer after delete = %v, want not found", err)
	}
}

// TestMCPServerRejectsNonStringCustomHeaders 覆盖 custom_headers 的 value 类型与 null 校验。
func TestMCPServerRejectsNonStringCustomHeaders(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	// 合法字符串值仍可入库；注册表侧才能解码成 map[string]string。
	valid := newMCPServer("validhdr")
	valid.CustomHeaders = `{"X-Retry":"3"}`
	if err := store.CreateMCPServer(ctx, valid); err != nil {
		t.Fatalf("CreateMCPServer(string header value): %v", err)
	}

	for i, raw := range []string{
		`{"X-Retry":3}`,
		`{"X-Flag":true}`,
		`{"X-Retry":null}`,
		`{"X-Retry":{"n":1}}`,
		`null`,
	} {
		srv := newMCPServer("badhdr" + string(rune('a'+i)))
		srv.CustomHeaders = raw
		if err := store.CreateMCPServer(ctx, srv); !model.IsValidationError(err) {
			t.Errorf("CreateMCPServer(custom_headers=%s) = %v, want validation error", raw, err)
		}
		if _, err := store.UpdateMCPServer(ctx, valid.ID, map[string]any{"custom_headers": raw}); !model.IsValidationError(err) {
			t.Errorf("UpdateMCPServer(custom_headers=%s) = %v, want validation error", raw, err)
		}
	}
	got, err := store.GetMCPServer(ctx, valid.ID)
	if err != nil {
		t.Fatalf("GetMCPServer: %v", err)
	}
	if got.CustomHeaders != `{"X-Retry":"3"}` {
		t.Fatalf("rejected updates changed stored headers = %q, want %q", got.CustomHeaders, `{"X-Retry":"3"}`)
	}
	if _, err := store.UpdateMCPServer(ctx, valid.ID, map[string]any{"custom_headers": `{"X-Flag":"yes"}`}); err != nil {
		t.Fatalf("UpdateMCPServer(valid custom headers): %v", err)
	}
}

// TestMCPKeyGrants 覆盖密钥级服务器授权的整体替换与读取。
func TestMCPKeyGrants(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	github := mustCreateMCPServer(t, store, "github")
	jira := mustCreateMCPServer(t, store, "jira")
	owner := mustCreateUser(t, store, "owner")
	key, _ := mustCreateAPIKey(t, store, owner.ID)

	grants := []model.APIKeyMCPServer{
		{MCPServerID: github.ID, AllowedTools: `["a"]`},
		{MCPServerID: jira.ID},
	}
	if err := store.ReplaceKeyMCPServers(ctx, key.ID, grants); err != nil {
		t.Fatalf("ReplaceKeyMCPServers: %v", err)
	}
	rows, err := store.ListKeyMCPServers(ctx, key.ID)
	if err != nil {
		t.Fatalf("ListKeyMCPServers: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("ListKeyMCPServers = %+v, want 2 rows", rows)
	}
	if rows[0].APIKeyID != key.ID || rows[0].ID == 0 || rows[0].CreatedAt.IsZero() {
		t.Errorf("grant row not backfilled: %+v", rows[0])
	}
	if rows[0].MCPServerID != github.ID || rows[0].AllowedTools != `["a"]` {
		t.Errorf("first grant = %+v", rows[0])
	}

	// 整体替换：旧授权行清空，只留新授权。
	if err := store.ReplaceKeyMCPServers(ctx, key.ID, []model.APIKeyMCPServer{
		{MCPServerID: jira.ID},
	}); err != nil {
		t.Fatalf("ReplaceKeyMCPServers(shrink): %v", err)
	}
	rows, err = store.ListKeyMCPServers(ctx, key.ID)
	if err != nil {
		t.Fatalf("ListKeyMCPServers: %v", err)
	}
	if len(rows) != 1 || rows[0].MCPServerID != jira.ID {
		t.Fatalf("grants after shrink = %+v", rows)
	}

	// 非法授权（服务器 id 为 0）与重复授权均不残留写入。
	if err := store.ReplaceKeyMCPServers(ctx, key.ID, []model.APIKeyMCPServer{
		{MCPServerID: 0},
	}); !model.IsValidationError(err) {
		t.Fatalf("ReplaceKeyMCPServers(zero server id) = %v, want validation error", err)
	}
	if err := store.ReplaceKeyMCPServers(ctx, key.ID, []model.APIKeyMCPServer{
		{MCPServerID: github.ID}, {MCPServerID: github.ID},
	}); !model.IsDuplicated(err) {
		t.Fatalf("ReplaceKeyMCPServers(duplicate grants) = %v, want duplicated", err)
	}
	rows, err = store.ListKeyMCPServers(ctx, key.ID)
	if err != nil {
		t.Fatalf("ListKeyMCPServers: %v", err)
	}
	if len(rows) != 1 || rows[0].MCPServerID != jira.ID {
		t.Fatalf("grants after rejected replaces = %+v, want the previous single grant", rows)
	}

	// 空列表 = 清空全部授权。
	if err := store.ReplaceKeyMCPServers(ctx, key.ID, nil); err != nil {
		t.Fatalf("ReplaceKeyMCPServers(clear): %v", err)
	}
	rows, err = store.ListKeyMCPServers(ctx, key.ID)
	if err != nil {
		t.Fatalf("ListKeyMCPServers: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("grants after clear = %+v, want none", rows)
	}
}

// TestMCPToolCalls 覆盖审计行写入与按保留期清理。
func TestMCPToolCalls(t *testing.T) {
	store, dsn := newTestStoreAt(t)
	ctx := testCtx()
	readDB := openReadDB(t, dsn)
	cutoff := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

	old := &model.MCPToolCall{
		RequestID: "req-old", ToolName: "issues", NamespacedToolName: "github-issues",
		CreatedAt: cutoff.Add(-time.Hour),
	}
	fresh := &model.MCPToolCall{
		RequestID: "req-new", ToolName: "issues", NamespacedToolName: "github-issues",
		CreatedAt: cutoff.Add(time.Hour),
	}
	if err := store.InsertMCPToolCall(ctx, old); err != nil {
		t.Fatalf("InsertMCPToolCall(old): %v", err)
	}
	if err := store.InsertMCPToolCall(ctx, fresh); err != nil {
		t.Fatalf("InsertMCPToolCall(fresh): %v", err)
	}
	if old.ID == 0 || fresh.ID == 0 {
		t.Fatalf("audit ids not backfilled: %d, %d", old.ID, fresh.ID)
	}
	if got := countRows(t, readDB, &model.MCPToolCall{}, ""); got != 2 {
		t.Fatalf("audit rows = %d, want 2", got)
	}

	n, err := store.DeleteMCPToolCallsBefore(ctx, cutoff)
	if err != nil {
		t.Fatalf("DeleteMCPToolCallsBefore: %v", err)
	}
	if n != 1 {
		t.Fatalf("DeleteMCPToolCallsBefore = %d, want 1", n)
	}
	if got := countRows(t, readDB, &model.MCPToolCall{}, ""); got != 1 {
		t.Fatalf("audit rows after prune = %d, want 1", got)
	}
}

// TestDeleteMCPServerCascadesGrants 覆盖删服务器时只清理引用它的授权行。
func TestDeleteMCPServerCascadesGrants(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	github := mustCreateMCPServer(t, store, "github")
	jira := mustCreateMCPServer(t, store, "jira")
	owner := mustCreateUser(t, store, "owner")
	key, _ := mustCreateAPIKey(t, store, owner.ID)
	if err := store.ReplaceKeyMCPServers(ctx, key.ID, []model.APIKeyMCPServer{
		{MCPServerID: github.ID}, {MCPServerID: jira.ID},
	}); err != nil {
		t.Fatalf("ReplaceKeyMCPServers: %v", err)
	}

	if err := store.DeleteMCPServer(ctx, github.ID); err != nil {
		t.Fatalf("DeleteMCPServer: %v", err)
	}
	rows, err := store.ListKeyMCPServers(ctx, key.ID)
	if err != nil {
		t.Fatalf("ListKeyMCPServers: %v", err)
	}
	if len(rows) != 1 || rows[0].MCPServerID != jira.ID {
		t.Fatalf("grants after delete = %+v, want only the jira grant", rows)
	}
}

// TestCountCredentialRefs 覆盖「一模型 + 一 MCP 服务器」引用同一凭据的总数与分别计数。
func TestCountCredentialRefs(t *testing.T) {
	store := newTestStore(t)
	ctx := testCtx()
	cred := mustCreateCredential(t, store, "cred", "sk-x")

	if n, err := store.CountCredentialRefs(ctx, cred.ID); err != nil || n != 0 {
		t.Fatalf("CountCredentialRefs(no refs) = (%d, %v)", n, err)
	}
	_, m := mustModelWithCredential(t, store, "ref-1", cred.ID)
	srv := newMCPServer("github")
	srv.AuthMode = "credential"
	srv.CredentialID = cred.ID
	if err := store.CreateMCPServer(ctx, srv); err != nil {
		t.Fatalf("CreateMCPServer(credential): %v", err)
	}

	if n, err := store.CountCredentialRefs(ctx, cred.ID); err != nil || n != 2 {
		t.Fatalf("CountCredentialRefs = (%d, %v), want 2", n, err)
	}
	if n, err := store.CountMCPCredentialRefs(ctx, cred.ID); err != nil || n != 1 {
		t.Fatalf("CountMCPCredentialRefs = (%d, %v), want 1", n, err)
	}
	if n, err := store.CountModelCredentialRefs(ctx, cred.ID); err != nil || n != 1 {
		t.Fatalf("CountModelCredentialRefs = (%d, %v), want 1", n, err)
	}

	// 删除 MCP 服务器后只剩模型引用。
	if err := store.DeleteMCPServer(ctx, srv.ID); err != nil {
		t.Fatalf("DeleteMCPServer: %v", err)
	}
	if n, err := store.CountCredentialRefs(ctx, cred.ID); err != nil || n != 1 {
		t.Fatalf("CountCredentialRefs after delete = (%d, %v), want 1", n, err)
	}
	// 解除模型引用后归零（删除凭据的前置条件）。
	if _, err := store.UpdateProviderModel(ctx, m.ID, map[string]any{"credential_id": 0}); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if n, err := store.CountCredentialRefs(ctx, cred.ID); err != nil || n != 0 {
		t.Fatalf("CountCredentialRefs after detach = (%d, %v), want 0", n, err)
	}
}
