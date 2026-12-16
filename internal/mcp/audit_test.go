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

// Package mcp_test 以黑盒方式测试 MCP 工具调用审计写入器与 tools/call 落审计行。
package mcp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/gorm"

	"aigate/internal/mcp"
	"aigate/internal/model"
	"aigate/internal/requestlog"
)

// auditFixture 提供隔离的临时库、真实的 MCP 上游注册表与已启动审计写入器的下游 mux。
type auditFixture struct {
	store   *model.Store
	readDB  *gorm.DB
	gateway *mcp.Gateway
	mux     *http.ServeMux
	server  *model.MCPServer
	keyID   uint
}

// newAuditFixture 与 tools_test.go 的夹具同构，但保留 dsn 以便直读审计表。
func newAuditFixture(t *testing.T, upstream string) *auditFixture {
	t.Helper()
	allowToolsLoopback(t)
	store, dsn := newTestStore(t)
	f := &auditFixture{store: store, readDB: openReadDB(t, dsn), mux: newAssemblyMux()}
	row := newMCPServer("alpha")
	row.URL = upstream
	f.server = mustCreateMCPServer(t, store, row)
	key := &model.APIKey{
		Name: "audit-key", UserID: 7, GroupID: 3,
		ProxyTokenHash: model.HashToken(toolsTokenA), ProxyTokenPrefix: toolsTokenA[:6], Enabled: true,
	}
	if err := store.CreateAPIKeyWithServiceModels(context.Background(), key, nil); err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	f.keyID = key.ID
	if err := store.ReplaceKeyMCPServers(context.Background(), key.ID,
		[]model.APIKeyMCPServer{{MCPServerID: f.server.ID, AllowedTools: "[]"}}); err != nil {
		t.Fatalf("ReplaceKeyMCPServers: %v", err)
	}
	gw := mcp.NewGateway(store)
	if err := gw.ReloadRegistry(context.Background()); err != nil {
		t.Fatalf("ReloadRegistry: %v", err)
	}
	gw.Register(f.mux)
	gw.Start(0)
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

// post 走真实下游路由发一次 JSON-RPC 请求。
func (f *auditFixture) post(t *testing.T, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return f.postWithContext(t, context.Background(), body, headers)
}

// postWithContext 允许测试在断言后取消请求 ctx，释放被 SDK 挂住的 POST。
func (f *auditFixture) postWithContext(t *testing.T, ctx context.Context, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	r = r.WithContext(ctx)
	r.Header.Set("x-api-key", toolsTokenA)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, r)
	return rec
}

// initialize 建连并取回 SDK 给出的会话 id。
func (f *auditFixture) initialize(t *testing.T) string {
	t.Helper()
	rec := f.post(t, toolsInitBody, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d (body=%q)", rec.Code, rec.Body.String())
	}
	id := rec.Header().Get(toolsSessionHdr)
	if id == "" {
		t.Fatal("initialize 响应缺少 Mcp-Session-Id")
	}
	return id
}

// auditRows 直读审计表（Store 只提供追加与清理，不提供读接口）。
func auditRows(t *testing.T, readDB *gorm.DB) []model.MCPToolCall {
	t.Helper()
	var rows []model.MCPToolCall
	if err := readDB.Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("read mcp_tool_calls: %v", err)
	}
	return rows
}

// waitAuditRows 等异步写入器把行数排到 want；并发写锁冲突时重试。
func waitAuditRows(t *testing.T, readDB *gorm.DB, want int) []model.MCPToolCall {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var rows []model.MCPToolCall
		if err := readDB.Order("id ASC").Find(&rows).Error; err == nil && len(rows) == want {
			return rows
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("mcp_tool_calls 行数未达到 %d，实得 %d", want, len(auditRows(t, readDB)))
	return nil
}

// TestCallWriterInsertsBatch 断言 Submit 后 Start/Stop 排空落库，且字段原样保留。
func TestCallWriterInsertsBatch(t *testing.T) {
	store, dsn := newTestStore(t)
	readDB := openReadDB(t, dsn)
	writer := mcp.NewCallWriter(store, 0) // buffer < 1 取 256
	want := model.MCPToolCall{
		RequestID: "req-batch", SessionID: "sess-batch",
		APIKeyID: 11, UserID: 7, GroupID: 3,
		MCPServerID: 5, MCPServerName: "alpha",
		ToolName: "echo", NamespacedToolName: "alpha-echo",
		ArgumentsBytes: 12, ResultBytes: 34,
		IsError: true, ErrorKind: "upstream_error", LatencyMS: 9,
		CreatedAt: time.Now().UTC().Add(-time.Minute).Truncate(time.Second),
	}
	writer.Submit(want)
	writer.Start()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	writer.Stop(ctx)

	rows := auditRows(t, readDB)
	if len(rows) != 1 {
		t.Fatalf("审计行数 = %d, want 1", len(rows))
	}
	got := rows[0]
	if got.ID == 0 || got.RequestID != want.RequestID || got.SessionID != want.SessionID ||
		got.APIKeyID != want.APIKeyID || got.UserID != want.UserID || got.GroupID != want.GroupID ||
		got.MCPServerID != want.MCPServerID || got.MCPServerName != want.MCPServerName ||
		got.ToolName != want.ToolName || got.NamespacedToolName != want.NamespacedToolName ||
		got.ArgumentsBytes != want.ArgumentsBytes || got.ResultBytes != want.ResultBytes ||
		got.IsError != want.IsError || got.ErrorKind != want.ErrorKind || got.LatencyMS != want.LatencyMS {
		t.Fatalf("审计行 = %+v, want %+v", got, want)
	}
	if delta := got.CreatedAt.Sub(want.CreatedAt); delta > time.Second || delta < -time.Second {
		t.Errorf("CreatedAt = %v, want %v", got.CreatedAt, want.CreatedAt)
	}
	if got := writer.Dropped(); got != 0 {
		t.Errorf("Dropped = %d, want 0", got)
	}
}

// TestCallWriterFullDoesNotBlock 断言队列满时 Submit 立即返回、只计数不阻塞。
func TestCallWriterFullDoesNotBlock(t *testing.T) {
	store, _ := newTestStore(t)
	writer := mcp.NewCallWriter(store, 1) // 不启动 consumer，制造满队列
	started := time.Now()
	for i := 0; i < 20; i++ {
		writer.Submit(model.MCPToolCall{ToolName: "echo", CreatedAt: time.Now().UTC()})
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("20 次 Submit 耗时 %v，队列满不应阻塞", elapsed)
	}
	if got := writer.Dropped(); got <= 0 {
		t.Fatalf("Dropped = %d, want > 0", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	writer.Stop(ctx)
}

// TestPruneRespectsRetention 断言 0 天不清、30 天删旧行且保留新行。
func TestPruneRespectsRetention(t *testing.T) {
	store, dsn := newTestStore(t)
	readDB := openReadDB(t, dsn)
	ctx := context.Background()
	old := &model.MCPToolCall{ToolName: "old", CreatedAt: time.Now().UTC().Add(-31 * 24 * time.Hour)}
	fresh := &model.MCPToolCall{ToolName: "fresh", CreatedAt: time.Now().UTC()}
	if err := store.InsertMCPToolCall(ctx, old); err != nil {
		t.Fatalf("InsertMCPToolCall(old): %v", err)
	}
	if err := store.InsertMCPToolCall(ctx, fresh); err != nil {
		t.Fatalf("InsertMCPToolCall(fresh): %v", err)
	}
	writer := mcp.NewCallWriter(store, 0)
	loopCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer.StartPruneLoop(loopCtx, 0)
	// 启动即清一次；0 天表示永久保留，不得删任何行。
	time.Sleep(150 * time.Millisecond)
	if rows := auditRows(t, readDB); len(rows) != 2 {
		t.Fatalf("retention=0 后审计行数 = %d, want 2", len(rows))
	}
	writer.StartPruneLoop(loopCtx, 30)
	rows := waitAuditRows(t, readDB, 1)
	if rows[0].ToolName != "fresh" {
		t.Fatalf("保留下来的行 = %+v, want fresh", rows[0])
	}
	writer.Stop(ctx)
}

// TestAuditStoresNoToken 断言审计模型只存正文的字节数，不存 arguments/result 正文。
func TestAuditStoresNoToken(t *testing.T) {
	typ := reflect.TypeOf(model.MCPToolCall{})
	bytesFields := map[string]bool{"ArgumentsBytes": false, "ResultBytes": false}
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.Name == "Arguments" || field.Name == "Result" {
			t.Errorf("审计模型不得有正文字段 %q", field.Name)
		}
		if strings.Contains(field.Name, "Arguments") || strings.Contains(field.Name, "Result") {
			if field.Type.Kind() != reflect.Int {
				t.Errorf("字段 %q 只能记字节数（int），实得 %v", field.Name, field.Type)
			}
			if _, ok := bytesFields[field.Name]; ok {
				bytesFields[field.Name] = true
			}
		}
	}
	for name, found := range bytesFields {
		if !found {
			t.Errorf("缺少字节数字段 %q", name)
		}
	}
	data, err := json.Marshal(model.MCPToolCall{ToolName: "echo", ArgumentsBytes: 3, ResultBytes: 4})
	if err != nil {
		t.Fatalf("marshal MCPToolCall: %v", err)
	}
	if strings.Contains(string(data), `"arguments"`) || strings.Contains(string(data), `"result"`) {
		t.Fatalf("审计行 JSON 含正文: %s", data)
	}
}

// startAuditBlockingUpstream 起一台工具会一直阻塞到 ctx 结束或测试放行的 SDK 上游。
func startAuditBlockingUpstream(t *testing.T, started chan<- struct{}, release <-chan struct{}) string {
	t.Helper()
	sdk := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "audit-blocking-upstream", Version: "v0.1.0"}, nil)
	sdkmcp.AddTool(sdk, &sdkmcp.Tool{Name: "block"},
		func(ctx context.Context, _ *sdkmcp.CallToolRequest, _ struct{}) (*sdkmcp.CallToolResult, any, error) {
			started <- struct{}{}
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-release:
				return &sdkmcp.CallToolResult{}, nil, nil
			}
		})
	up := httptest.NewServer(sdkmcp.NewStreamableHTTPHandler(
		func(*http.Request) *sdkmcp.Server { return sdk }, nil))
	t.Cleanup(up.Close)
	return up.URL
}

// TestCallToolWritesAuditRow 断言 IsError=true 的调用落一行元数据；ctx 取消（MCP
// notifications/cancelled）不落行。HTTP 级 TCP 断连是 M1 已知限制（§8.9 step 7 waiver），
// 本用例不覆盖、也不冒充该场景。
func TestCallToolWritesAuditRow(t *testing.T) {
	t.Run("IsError 落审计行", func(t *testing.T) {
		up := startToolsUpstream(t, []string{"echo", "boom"}, 0, map[string]bool{"boom": true})
		f := newAuditFixture(t, up)
		id := f.initialize(t)
		args := `{"msg":"plain-secret-do-not-store"}`
		rec := f.post(t, callToolBody(2, "alpha-boom", args), map[string]string{toolsSessionHdr: id})
		if rec.Code != http.StatusOK {
			t.Fatalf("tools/call status = %d (body=%q)", rec.Code, rec.Body.String())
		}
		resp := decodeRPC(t, rec.Body.String())
		if resp.Error != nil {
			t.Fatalf("IsError 属于结果级错误，不应返回 JSON-RPC error: %+v", resp.Error)
		}
		var result struct {
			IsError bool `json:"isError"`
		}
		if err := json.Unmarshal(resp.Result, &result); err != nil {
			t.Fatalf("decode tools/call result: %v", err)
		}
		if !result.IsError {
			t.Fatal("上游 isError 应为 true")
		}

		rows := waitAuditRows(t, f.readDB, 1)
		got := rows[0]
		want := model.MCPToolCall{
			RequestID: rec.Header().Get(requestlog.RequestIDHeader), SessionID: id,
			APIKeyID: f.keyID, UserID: 7, GroupID: 3,
			MCPServerID: f.server.ID, MCPServerName: "alpha",
			ToolName: "boom", NamespacedToolName: "alpha-boom",
			ArgumentsBytes: len(args), IsError: true, ErrorKind: "",
		}
		if want.RequestID == "" {
			t.Fatal("tools/call 响应缺少 X-AIGate-Request-Id")
		}
		if got.RequestID != want.RequestID || got.SessionID != want.SessionID ||
			got.APIKeyID != want.APIKeyID || got.UserID != want.UserID || got.GroupID != want.GroupID ||
			got.MCPServerID != want.MCPServerID || got.MCPServerName != want.MCPServerName ||
			got.ToolName != want.ToolName || got.NamespacedToolName != want.NamespacedToolName ||
			got.ArgumentsBytes != want.ArgumentsBytes || got.IsError != want.IsError ||
			got.ErrorKind != want.ErrorKind {
			t.Fatalf("审计行 = %+v, want %+v", got, want)
		}
		if got.ResultBytes <= 0 || got.LatencyMS < 0 || got.CreatedAt.IsZero() {
			t.Errorf("字节数/耗时/创建时间未填: %+v", got)
		}
		// 只存元数据：正文与调用参数不得进审计表。
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("marshal audit row: %v", err)
		}
		if strings.Contains(string(raw), "plain-secret-do-not-store") || strings.Contains(string(raw), "boom:") {
			t.Fatalf("审计行含调用正文: %s", raw)
		}
	})

	t.Run("ctx 取消不写行", func(t *testing.T) {
		started := make(chan struct{}, 4)
		release := make(chan struct{})
		defer close(release)
		up := startAuditBlockingUpstream(t, started, release)
		f := newAuditFixture(t, up)
		id := f.initialize(t)
		hdr := map[string]string{toolsSessionHdr: id}
		// 阻塞中的 tools/call：SDK 会一直等 handler 返回，取消通知需并发发出。
		callCtx, cancelCall := context.WithCancel(context.Background())
		defer cancelCall()
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.postWithContext(t, callCtx, callToolBody(5, "alpha-block", `{}`), hdr)
		}()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("阻塞工具未被调用，无法验证 ctx 取消路径")
		}
		// 发的是应用层取消通知 notifications/cancelled（不是 HTTP 级 TCP 断连）：
		// SDK 的 Preempt/CancelFromPeer 取消该请求 handler 的 ctx。SDK v1.9.1 对
		// stateful Streamable/SSE 在 connect 里 detach HTTP 请求 ctx，故 HTTP 级断连
		// 在 M1 不可达，留 M2 重连/续传期评估（§8.9 step 7 waiver）。
		cancelBody := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`
		rec := f.post(t, cancelBody, hdr)
		if rec.Code != http.StatusAccepted && rec.Code != http.StatusOK {
			t.Fatalf("notifications/cancelled status = %d (body=%q)", rec.Code, rec.Body.String())
		}
		// 给 handler 返回与可能的 Submit 留出窗口；ctx 取消的请求不得落审计行。
		time.Sleep(400 * time.Millisecond)
		if rows := auditRows(t, f.readDB); len(rows) != 0 {
			t.Fatalf("ctx 取消后仍有 %d 行审计记录: %+v", len(rows), rows)
		}
		// SDK 对已取消的请求不写响应，POST 要由客户端 ctx 结束来释放。
		cancelCall()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("取消请求后 tools/call 的 POST 仍被挂住")
		}
	})
}

// TestCallToolConnectErrorKinds 断言连接期失败的 error_kind 与 RPC 文案 / 目录 outcome
// 归类一致：凭据不可用不是 upstream_unreachable（final review Minor 3）。
func TestCallToolConnectErrorKinds(t *testing.T) {
	up := startToolsUpstream(t, []string{"echo"}, 0, nil)
	f := newAuditFixture(t, up)
	disabled := newToolsCredential(t, f.store, false)
	gamma := mustCreateMCPServer(t, f.store, func() *model.MCPServer {
		row := newMCPServer("gamma")
		row.AuthMode = "credential"
		row.CredentialID = disabled
		return row
	}())
	dead := httptest.NewServer(http.NotFoundHandler())
	badURL := dead.URL + "/mcp"
	dead.Close()
	delta := mustCreateMCPServer(t, f.store, func() *model.MCPServer {
		row := newMCPServer("delta")
		row.URL = badURL
		return row
	}())
	if err := f.store.ReplaceKeyMCPServers(context.Background(), f.keyID, []model.APIKeyMCPServer{
		{MCPServerID: f.server.ID, AllowedTools: "[]"},
		{MCPServerID: gamma.ID, AllowedTools: "[]"},
		{MCPServerID: delta.ID, AllowedTools: "[]"},
	}); err != nil {
		t.Fatalf("ReplaceKeyMCPServers: %v", err)
	}
	if err := f.gateway.ReloadRegistry(context.Background()); err != nil {
		t.Fatalf("ReloadRegistry: %v", err)
	}
	id := f.initialize(t)
	hdr := map[string]string{toolsSessionHdr: id}

	resp := decodeRPC(t, f.post(t, callToolBody(2, "gamma-echo", `{}`), hdr).Body.String())
	if resp.Error == nil || resp.Error.Message != msgCredentialGone {
		t.Fatalf("凭据不可用响应 = %+v, want -32603 %q", resp.Error, msgCredentialGone)
	}
	rows := waitAuditRows(t, f.readDB, 1)
	if got := rows[0].ErrorKind; got != mcp.ErrorKindUpstreamError {
		t.Errorf("凭据不可用 error_kind = %q, want %q", got, mcp.ErrorKindUpstreamError)
	}

	resp = decodeRPC(t, f.post(t, callToolBody(3, "delta-echo", `{}`), hdr).Body.String())
	if resp.Error == nil {
		t.Fatal("上游连接失败应返回 -32603")
	}
	rows = waitAuditRows(t, f.readDB, 2)
	if got := rows[1].ErrorKind; got != mcp.ErrorKindUpstreamUnreachable {
		t.Errorf("上游连接失败 error_kind = %q, want %q", got, mcp.ErrorKindUpstreamUnreachable)
	}
}
