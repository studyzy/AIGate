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
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"aigate/internal/model"
)

// ---------------------------------------------------------------------------
// 响应结构（仅本文件使用）
// ---------------------------------------------------------------------------

type importSummaryResp struct {
	Created int `json:"created"`
	Skipped int `json:"skipped"`
	Errors  int `json:"errors"`
}

type importDetailResp struct {
	Kind    string `json:"kind"`
	Ref     string `json:"ref"`
	Action  string `json:"action"`
	Message string `json:"message"`
}

type importResp struct {
	DryRun  bool               `json:"dry_run"`
	Summary importSummaryResp  `json:"summary"`
	Details []importDetailResp `json:"details"`
}

// ---------------------------------------------------------------------------
// 夹具
// ---------------------------------------------------------------------------

// importFixture 返回一份覆盖七段实体的导入载荷（五段业务实体 + 分组 + 用户）：
// 分组 g1（合法 day 规则）+ 用户 alice（属 g1）+ 凭据 cred-mock +
// 上游模型 mock/m1（引用 cred-mock）+ 下游名 chat-a + 关联边（chat-a → mock/m1）+
// 密钥 k1（按下游名 chat-a 绑定）。
func importFixture(dryRun bool) map[string]any {
	return map[string]any{
		"dry_run": dryRun,
		"user_groups": []map[string]any{
			{"name": "g1", "token_quota_rules": `[{"mode":"day","limit":100}]`},
		},
		"users": []map[string]any{
			{"username": "alice", "role": "user", "group": "g1"},
		},
		"credentials": []map[string]any{
			{"name": "cred-mock", "secrets": []map[string]any{
				{"key": "Authorization", "value": "Bearer sk-up", "location": "header"},
			}},
		},
		"provider_models": []map[string]any{ // renamed:asserts-absence
			{
				"provider": "mock", "model_id": "m1", "model_name": "M1",
				"url": "http://upstream.example/v1", "credential": "cred-mock",
				"model_type": "openai-completions", "quota_day": -1, "enabled": true,
			},
		},
		"service_models": []map[string]any{ // renamed:asserts-absence
			{
				"name": "chat-a", "display_name": "Chat A",
				"routing_strategy": "decision", "routing_strategy_args": `{"decision_model_id":1}`,
			},
		},
		"targets": []map[string]any{
			{"service_model": "chat-a", "provider": "mock", "model_id": "m1", "priority": 0},
		},
		"keys": []map[string]any{
			{
				"name": "k1", "user": "alice", "group": "g1", "max_tokens": 0,
				"token":          "sk-legacy-plain",
				"service_models": []string{"chat-a"}, // renamed:asserts-absence
			},
		},
	}
}

// importFixtureItems 是 importFixture 首次导入产生的 created 条目数：
// 7 条显式条目 + 自动创建的路由实例与候选边各 1 条（mock/m1）。
const importFixtureItems = 9

// importFixtureBaseItems 是 importFixture 显式声明的条目数；重跑时全部 skipped
// （自动 ensure 只对本次新建的上游模型组执行，重跑不产生自动创建明细）。
const importFixtureBaseItems = 7

// runImport 提交导入载荷并解析响应。
func runImport(t *testing.T, srv *httptest.Server, adminToken string, payload map[string]any) (importResp, []byte) {
	t.Helper()
	status, body := doRequest(t, srv, http.MethodPost, "/admin/import", adminToken, payload)
	assertStatus(t, status, http.StatusOK, body)
	return mustDecode[importResp](t, body), body
}

// findDetail 按 kind+ref 查找明细；找不到即失败。
func findDetail(t *testing.T, resp importResp, kind, ref string) importDetailResp {
	t.Helper()
	for _, d := range resp.Details {
		if d.Kind == kind && d.Ref == ref {
			return d
		}
	}
	t.Fatalf("kind=%s ref=%s not found in details (details=%+v)", kind, ref, resp.Details)
	return importDetailResp{}
}

// findSkippedDetail 查找 kind+ref 的 skipped 明细（自动 ensure 名称冲突以 skipped 告警）。
func findSkippedDetail(resp importResp, kind, ref string) *importDetailResp {
	for i := range resp.Details {
		d := resp.Details[i]
		if d.Kind == kind && d.Ref == ref && d.Action == "skipped" {
			return &resp.Details[i]
		}
	}
	return nil
}

// countDetails 统计某 kind 下某 action 的明细条数。
func countDetails(resp importResp, kind, action string) int {
	n := 0
	for _, d := range resp.Details {
		if d.Kind == kind && d.Action == action {
			n++
		}
	}
	return n
}

// assertCounts 断言明细条数与 summary 自洽。
func assertCounts(t *testing.T, resp importResp) {
	t.Helper()
	if got := len(resp.Details); got != resp.Summary.Created+resp.Summary.Skipped+resp.Summary.Errors {
		t.Fatalf("details count %d inconsistent with summary %+v", got, resp.Summary)
	}
}

// findGroupByName / findProviderModel / findServiceModel / findUserByName 是在切片上的查找辅助。
func findGroupByName(groups []model.Group, name string) *model.Group {
	for i := range groups {
		if groups[i].Name == name {
			return &groups[i]
		}
	}
	return nil
}

func findProviderModel(models []model.AIModel, modelID string) *model.AIModel {
	for i := range models {
		if models[i].ModelID == modelID {
			return &models[i]
		}
	}
	return nil
}

func findServiceModel(models []model.AIModel, name string) *model.AIModel {
	for i := range models {
		if models[i].Name == name {
			return &models[i]
		}
	}
	return nil
}

func findUserByName(users []model.User, name string) *model.User {
	for i := range users {
		if users[i].Username == name {
			return &users[i]
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 用例
// ---------------------------------------------------------------------------

// TestImportFiveSegments 验证五段 payload 各自落库，且跨段引用（凭据名 / 四元组 / 下游名）
// 在同一个请求内解析成功。
func TestImportFiveSegments(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()

	resp, raw := runImport(t, srv, adminToken, importFixture(false))

	if want := (importSummaryResp{Created: importFixtureItems}); resp.Summary != want {
		t.Fatalf("summary = %+v, want %+v (details=%+v)", resp.Summary, want, resp.Details)
	}
	assertCounts(t, resp)
	// 凭据明文与密钥明文都不回显。
	for _, secret := range []string{"sk-legacy-plain", "sk-up"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("response body echoed plaintext %q: %s", secret, raw)
		}
	}
	for _, d := range resp.Details {
		if d.Message != "" {
			t.Fatalf("success entry should not carry message: %+v", d)
		}
	}
	// 五段业务实体 + 分组 + 用户各一条明细；自动 ensure 另建 1 个路由实例与 1 条候选边。
	for _, tc := range []struct {
		kind string
		want int
	}{
		{"group", 1}, {"user", 1}, {"credential", 1}, {"provider_model", 1},
		{"service_model", 2}, {"target", 2}, {"key", 1},
	} {
		if got := countDetails(resp, tc.kind, "created"); got != tc.want {
			t.Fatalf("kind %s created = %d, want %d (details=%+v)", tc.kind, got, tc.want, resp.Details)
		}
	}

	// 1) 凭据：secrets 多密钥项契约原样保留。
	credentials, err := store.ListCredentials(ctx)
	if err != nil {
		t.Fatalf("ListCredentials: %v", err)
	}
	if len(credentials) != 1 || credentials[0].Name != "cred-mock" {
		t.Fatalf("credentials = %+v, want one cred-mock", credentials)
	}
	secrets, err := credentials[0].GetSecrets()
	if err != nil {
		t.Fatalf("GetSecrets: %v", err)
	}
	if len(secrets) != 1 || secrets[0].Key != "Authorization" ||
		secrets[0].Value != "Bearer sk-up" || secrets[0].Location != model.SecretLocationHeader {
		t.Fatalf("secrets = %+v", secrets)
	}

	// 2) 上游模型：引用凭据、不再保存任何模型自带密钥。
	models, err := store.ListProviderModels(ctx)
	if err != nil {
		t.Fatalf("ListProviderModels: %v", err)
	}
	m1 := findProviderModel(models, "m1")
	if m1 == nil {
		t.Fatalf("provider model m1 not persisted")
	}
	if m1.Provider != "mock" || m1.URL != "http://upstream.example/v1" || m1.ProtocolType != model.ModelTypeOpenAI {
		t.Fatalf("m1 = %+v", m1)
	}
	if m1.CredentialID != credentials[0].ID {
		t.Fatalf("m1.credential_id = %d, want %d", m1.CredentialID, credentials[0].ID)
	}
	if m1.QuotaDay != -1 || !m1.Enabled {
		t.Fatalf("m1 quota_day=%d enabled=%v, want -1/true", m1.QuotaDay, m1.Enabled)
	}

	// 3) 下游名：name_key 由 name 归一化生成。
	services, err := store.ListServiceModels(ctx)
	if err != nil {
		t.Fatalf("ListServiceModels: %v", err)
	}
	chatA := findServiceModel(services, "chat-a")
	if chatA == nil {
		t.Fatalf("service model chat-a not persisted")
	}
	if chatA.NameKey != "chat-a" || chatA.RoutingStrategy != "decision" || !chatA.Enabled {
		t.Fatalf("chat-a = %+v", chatA)
	}

	// 4) 关联边：指向刚创建的上游模型。
	targets, err := store.ListAIModelTargets(ctx, chatA.ID)
	if err != nil {
		t.Fatalf("ListAIModelTargets: %v", err)
	}
	if len(targets) != 1 || targets[0].UpstreamID != m1.ID ||
		targets[0].Scope != model.RouterScopeGlobal || targets[0].ScopeID != 0 || !targets[0].Enabled {
		t.Fatalf("targets = %+v, want one global edge to m1(%d)", targets, m1.ID)
	}

	// 5) 密钥：按 token 哈希可查，可见性绑定指向下游名。
	key, err := store.GetAPIKeyByTokenHash(ctx, model.HashToken("sk-legacy-plain"))
	if err != nil {
		t.Fatalf("query by imported token hash: %v", err)
	}
	if key.ProxyTokenPrefix != model.DisplayTokenPrefix("sk-legacy-plain") {
		t.Fatalf("proxy_token_prefix = %q", key.ProxyTokenPrefix)
	}
	bound, err := store.ListKeyServiceModels(ctx, key.ID, false)
	if err != nil {
		t.Fatalf("ListKeyServiceModels: %v", err)
	}
	if len(bound) != 1 || bound[0].ID != chatA.ID {
		t.Fatalf("bound service models = %+v, want chat-a(%d)", bound, chatA.ID)
	}
}

// TestImportProviderModelCapabilitiesAndAutoServiceModel 验证导入的能力字段写入上游模型并复制到
// 自动创建的路由实例；真实导入与 dry_run 的 details 都列出自动创建的 service_model/target，
// 且 dry_run 不写库。
func TestImportProviderModelCapabilitiesAndAutoServiceModel(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()
	payload := map[string]any{
		"dry_run": true,
		"provider_models": []map[string]any{{ // renamed:asserts-absence
			"provider": "acme", "model_id": "m-auto", "model_name": "Auto",
			"url": "http://upstream.example/v1", "model_type": "openai-completions",
			"context_window": 64000, "max_output_tokens": 2048,
			"supports_image": true, "effort_levels": []string{"high", "low"},
		}},
	}

	dry, _ := runImport(t, srv, adminToken, payload)
	if dry.Summary.Errors != 0 {
		t.Fatalf("dry run summary = %+v, want no errors", dry.Summary)
	}
	if d := findDetail(t, dry, "service_model", "acme/m-auto"); d.Action != "created" {
		t.Fatalf("dry run service_model detail = %+v, want created", d)
	}
	if d := findDetail(t, dry, "target", "acme/m-auto→acme/m-auto"); d.Action != "created" {
		t.Fatalf("dry run target detail = %+v, want created", d)
	}
	models, err := store.ListProviderModels(ctx)
	if err != nil || len(models) != 0 {
		t.Fatalf("dry run persisted provider models = %+v, err = %v", models, err)
	}
	services, err := store.ListServiceModels(ctx)
	if err != nil || len(services) != 0 {
		t.Fatalf("dry run persisted service models = %+v, err = %v", services, err)
	}

	payload["dry_run"] = false
	resp, _ := runImport(t, srv, adminToken, payload)
	if resp.Summary.Errors != 0 {
		t.Fatalf("summary = %+v, want no errors", resp.Summary)
	}
	if d := findDetail(t, resp, "service_model", "acme/m-auto"); d.Action != "created" {
		t.Fatalf("service_model detail = %+v, want created", d)
	}
	if d := findDetail(t, resp, "target", "acme/m-auto→acme/m-auto"); d.Action != "created" {
		t.Fatalf("target detail = %+v, want created", d)
	}

	models, err = store.ListProviderModels(ctx)
	if err != nil || len(models) != 1 {
		t.Fatalf("provider models = %+v, err = %v", models, err)
	}
	pm := models[0]
	if pm.ContextWindow != 64000 || pm.MaxOutputTokens != 2048 || !pm.SupportsImage || pm.EffortLevels != "low,high" {
		t.Fatalf("provider model capabilities = %+v", pm)
	}
	services, err = store.ListServiceModels(ctx)
	if err != nil || len(services) != 1 {
		t.Fatalf("service models = %+v, err = %v", services, err)
	}
	svc := services[0]
	if svc.Name != "acme/m-auto" || svc.RoutingStrategy != model.AutoServiceModelStrategy ||
		svc.AutoKey == nil || *svc.AutoKey != model.AutoServiceModelKey("acme", "m-auto") ||
		svc.ContextWindow != 64000 || svc.MaxOutputTokens != 2048 || !svc.SupportsImage ||
		svc.EffortLevels != "low,high" {
		t.Fatalf("auto service model = %+v", svc)
	}
	targets, err := store.ListAIModelTargets(ctx, svc.ID)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets = %+v, err = %v", targets, err)
	}
	if targets[0].UpstreamID != pm.ID || !targets[0].AutoCreated ||
		targets[0].Scope != model.RouterScopeGlobal || targets[0].ScopeID != 0 {
		t.Fatalf("auto target = %+v", targets[0])
	}
}

// TestImportExplicitSameNameServiceModelIsNotHijacked 验证显式导入的同名路由实例优先：
// 自动 ensure 按名称冲突跳过（记 skipped 而非 error），不接管、不追加自动候选边；
// dry_run 也按本次已计划的路由实例判定同名冲突。
func TestImportExplicitSameNameServiceModelIsNotHijacked(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()
	payload := map[string]any{
		"dry_run": true,
		"provider_models": []map[string]any{{ // renamed:asserts-absence
			"provider": "acme", "model_id": "m", "model_name": "M",
			"url": "http://upstream.example/v1", "model_type": "openai-completions",
		}},
		"service_models": []map[string]any{{ // renamed:asserts-absence
			"name": "acme/m", "display_name": "Explicit",
			"routing_strategy": "decision", "routing_strategy_args": `{"decision_model_id":1}`,
		}},
	}

	dry, _ := runImport(t, srv, adminToken, payload)
	if dry.Summary.Errors != 0 {
		t.Fatalf("dry run summary = %+v, want no errors", dry.Summary)
	}
	if d := findSkippedDetail(dry, "service_model", "acme/m"); d == nil || d.Message == "" {
		t.Fatalf("dry run details = %+v, want skipped auto service model with message", dry.Details)
	}
	services, err := store.ListServiceModels(ctx)
	if err != nil || len(services) != 0 {
		t.Fatalf("dry run persisted service models = %+v, err = %v", services, err)
	}

	payload["dry_run"] = false
	resp, _ := runImport(t, srv, adminToken, payload)
	if resp.Summary.Errors != 0 || resp.Summary.Skipped != 1 {
		t.Fatalf("summary = %+v, want no errors and one skipped", resp.Summary)
	}
	if d := findSkippedDetail(resp, "service_model", "acme/m"); d == nil || d.Message == "" {
		t.Fatalf("details = %+v, want skipped auto service model with message", resp.Details)
	}
	services, err = store.ListServiceModels(ctx)
	if err != nil || len(services) != 1 {
		t.Fatalf("service models = %+v, err = %v", services, err)
	}
	got := services[0]
	if got.Name != "acme/m" || got.DisplayName != "Explicit" || got.RoutingStrategy != "decision" ||
		got.RoutingStrategyArgs != `{"decision_model_id":1}` ||
		got.ContextWindow != 0 || got.MaxOutputTokens != 0 || got.SupportsImage || got.EffortLevels != "" ||
		got.AutoKey != nil {
		t.Fatalf("explicit same-name service model changed = %+v", got)
	}
	targets, err := store.ListAIModelTargets(ctx, got.ID)
	if err != nil || len(targets) != 0 {
		t.Fatalf("explicit service model targets = %+v, err = %v, want none", targets, err)
	}
}

// TestImportProviderModelCapabilityValidation 验证导入的能力声明与模型创建同口径校验：
// 负的窗口/输出上限与非法 effort 等级逐条报错且不落库。
func TestImportProviderModelCapabilityValidation(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()
	payload := map[string]any{
		"provider_models": []map[string]any{ // renamed:asserts-absence
			{"provider": "acme", "model_id": "bad-ctx", "url": "http://upstream.example/v1",
				"model_type": "openai-completions", "context_window": -1},
			{"provider": "acme", "model_id": "bad-out", "url": "http://upstream.example/v1",
				"model_type": "openai-completions", "max_output_tokens": -1},
			{"provider": "acme", "model_id": "bad-effort", "url": "http://upstream.example/v1",
				"model_type": "openai-completions", "effort_levels": []string{"extreme"}},
			{"provider": "acme", "model_id": "ok", "url": "http://upstream.example/v1",
				"model_type": "openai-completions", "context_window": 0, "max_output_tokens": 0,
				"supports_image": false, "effort_levels": []string{}},
		},
	}
	resp, _ := runImport(t, srv, adminToken, payload)

	// 合法 ok + 自动路由实例 + 自动候选边共 3 条 created；3 条非法能力声明记 error。
	if want := (importSummaryResp{Created: 3, Errors: 3}); resp.Summary != want {
		t.Fatalf("summary = %+v, want %+v (details=%+v)", resp.Summary, want, resp.Details)
	}
	for _, tc := range []struct{ ref, message string }{
		{"acme/bad-ctx", "context_window must not be negative"},
		{"acme/bad-out", "max_output_tokens must not be negative"},
		{"acme/bad-effort", "effort_levels contains an unknown level: extreme"},
	} {
		d := findDetail(t, resp, "provider_model", tc.ref)
		if d.Action != "error" || d.Message != tc.message {
			t.Fatalf("ref %q detail = %+v, want error %q", tc.ref, d, tc.message)
		}
	}
	models, err := store.ListProviderModels(ctx)
	if err != nil || len(models) != 1 || models[0].ModelID != "ok" {
		t.Fatalf("provider models = %+v, err = %v, want only ok", models, err)
	}
}

// TestImportCredentialsBeforeProviderModels 验证 credentials 段先于 provider-models 处理，
// 因此上游模型可以在同一个请求里按名字引用刚创建的凭据；引用缺失则逐条报错。
func TestImportCredentialsBeforeProviderModels(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()

	payload := map[string]any{
		"dry_run": false,
		"credentials": []map[string]any{
			{"name": "cred-a", "secrets": []map[string]any{{"key": "x-api-key", "value": "sk-cred-a"}}},
		},
		"provider_models": []map[string]any{ // renamed:asserts-absence
			{"provider": "mock", "model_id": "ok", "url": "http://upstream.example/v1",
				"credential": "cred-a", "model_type": "openai-completions"},
			{"provider": "mock", "model_id": "bad", "url": "http://upstream.example/v1",
				"credential": "ghost-cred", "model_type": "openai-completions"},
		},
	}
	resp, _ := runImport(t, srv, adminToken, payload)

	// cred-a + 合法上游 ok + 为 mock/ok 自动创建的路由实例与候选边；bad 无自动创建。
	if want := (importSummaryResp{Created: 4, Errors: 1}); resp.Summary != want {
		t.Fatalf("summary = %+v, want %+v (details=%+v)", resp.Summary, want, resp.Details)
	}
	bad := findDetail(t, resp, "provider_model", "mock/bad")
	if bad.Action != "error" || bad.Message != "credential not found: ghost-cred" {
		t.Fatalf("bad detail = %+v", bad)
	}

	credentials, err := store.ListCredentials(ctx)
	if err != nil || len(credentials) != 1 {
		t.Fatalf("credentials = %+v, err = %v", credentials, err)
	}
	models, err := store.ListProviderModels(ctx)
	if err != nil {
		t.Fatalf("ListProviderModels: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("models = %+v, want only the resolvable one", models)
	}
	if models[0].ModelID != "ok" || models[0].CredentialID != credentials[0].ID {
		t.Fatalf("model = %+v, want ok referencing cred %d", models[0], credentials[0].ID)
	}
}

// TestImportIdempotency 验证七段各自的幂等键：重跑全部 skipped，且不产生重复数据。
func TestImportIdempotency(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()

	first, _ := runImport(t, srv, adminToken, importFixture(false))
	if want := (importSummaryResp{Created: importFixtureItems}); first.Summary != want {
		t.Fatalf("first import summary = %+v, want %+v", first.Summary, want)
	}

	second, _ := runImport(t, srv, adminToken, importFixture(false))
	if want := (importSummaryResp{Skipped: importFixtureBaseItems}); second.Summary != want {
		t.Fatalf("second import summary = %+v, want %+v", second.Summary, want)
	}
	assertCounts(t, second)
	for _, d := range second.Details {
		if d.Action != "skipped" {
			t.Fatalf("second import entry %+v should be skipped", d)
		}
	}

	groups, _ := store.ListGroups(ctx)
	users, _ := store.ListUsers(ctx)
	credentials, _ := store.ListCredentials(ctx)
	models, _ := store.ListProviderModels(ctx)
	services, _ := store.ListServiceModels(ctx)
	keys, _ := store.ListAPIKeys(ctx)
	targets := 0
	for i := range services {
		rows, err := store.ListAIModelTargets(ctx, services[i].ID)
		if err != nil {
			t.Fatalf("ListAIModelTargets: %v", err)
		}
		targets += len(rows)
	}
	if len(groups) != 1 || len(users) != 2 || len(credentials) != 1 || len(models) != 1 ||
		len(services) != 2 || targets != 2 || len(keys) != 1 {
		t.Fatalf(
			"repeated import produced duplicate data: groups=%d users=%d credentials=%d models=%d services=%d targets=%d keys=%d",
			len(groups), len(users), len(credentials), len(models), len(services), targets, len(keys),
		)
	}
}

// TestImportIdempotencySamePayloadDuplicateTarget 验证同一份 payload 内重复的四元组按
// 「已存在」处理（第二次 skipped），不会撞唯一约束报错。
func TestImportIdempotencySamePayloadDuplicateTarget(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)

	payload := importFixture(false)
	payload["targets"] = []map[string]any{
		{"service_model": "chat-a", "provider": "mock", "model_id": "m1", "priority": 0},
		{"service_model": "chat-a", "provider": "mock", "model_id": "m1", "priority": 9},
	}
	resp, _ := runImport(t, srv, adminToken, payload)

	if want := (importSummaryResp{Created: importFixtureItems, Skipped: 1, Errors: 0}); resp.Summary != want {
		t.Fatalf("summary = %+v, want %+v (details=%+v)", resp.Summary, want, resp.Details)
	}

	// 反向：同一下游名的两条边指向**不同**上游，必须都算新建——dry_run 下两个上游的
	// ID 都还是占位 0，只有按上游身份去重才区分得开（全新库，避免上面的真实导入干扰）。
	srv2, _, adminToken2 := newAdminServer(t)
	payload = importFixture(true)
	payload["provider_models"] = []map[string]any{ // renamed:asserts-absence
		{"provider": "mock", "model_id": "m1", "url": "http://upstream.example/v1",
			"credential": "cred-mock", "model_type": "openai-completions"},
		{"provider": "mock", "model_id": "m2", "url": "http://upstream.example/v1",
			"credential": "cred-mock", "model_type": "openai-completions"},
	}
	payload["targets"] = []map[string]any{
		{"service_model": "chat-a", "provider": "mock", "model_id": "m1", "priority": 0},
		{"service_model": "chat-a", "provider": "mock", "model_id": "m2", "priority": 1},
	}
	resp2, _ := runImport(t, srv2, adminToken2, payload)
	// 夹具原有 1 个上游 + 1 条边被替换成 2 个上游 + 2 条边（显式多 2 条），
	// 两个新建上游组还各自自动创建 1 个路由实例与 1 条候选边（再多 4 条）。
	if want := (importSummaryResp{Created: importFixtureItems + 4}); resp2.Summary != want {
		t.Fatalf("two distinct upstreams summary = %+v, want %+v (details=%+v)",
			resp2.Summary, want, resp2.Details)
	}
	if got := countDetails(resp2, "target", "created"); got != 4 {
		t.Fatalf("target created = %d, want 4 (details=%+v)", got, resp2.Details)
	}
}

// TestImportDryRun 验证 dry_run 覆盖全部七段：只返回计划、不写任何表；
// 且计划阶段同样做引用校验（与真实导入结论一致）。
func TestImportDryRun(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()

	resp, _ := runImport(t, srv, adminToken, importFixture(true))
	if !resp.DryRun {
		t.Fatalf("dry_run = false, want true")
	}
	if want := (importSummaryResp{Created: importFixtureItems}); resp.Summary != want {
		t.Fatalf("dry run summary = %+v, want %+v (details=%+v)", resp.Summary, want, resp.Details)
	}
	assertCounts(t, resp)
	for _, d := range resp.Details {
		if d.Action != "created" {
			t.Fatalf("dry run entry %+v should be created", d)
		}
	}

	groups, _ := store.ListGroups(ctx)
	users, _ := store.ListUsers(ctx)
	credentials, _ := store.ListCredentials(ctx)
	models, _ := store.ListProviderModels(ctx)
	services, _ := store.ListServiceModels(ctx)
	keys, _ := store.ListAPIKeys(ctx)
	if len(groups) != 0 || len(credentials) != 0 || len(models) != 0 || len(services) != 0 || len(keys) != 0 {
		t.Fatalf("dry run persisted data: groups=%d credentials=%d models=%d services=%d keys=%d",
			len(groups), len(credentials), len(models), len(services), len(keys))
	}
	if len(users) != 1 { // 仅 newAdminServer 预置的 root
		t.Fatalf("users after dry run = %d, want 1 (root only)", len(users))
	}

	// 预演后真实导入仍全新建（无残留半成品）。
	real, _ := runImport(t, srv, adminToken, importFixture(false))
	if want := (importSummaryResp{Created: importFixtureItems}); real.Summary != want {
		t.Fatalf("real import after dry run summary = %+v, want %+v", real.Summary, want)
	}
}

// TestImportDryRunValidatesReferences 验证预演同样做引用校验：绑定缺失下游名记错误。
func TestImportDryRunValidatesReferences(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)

	payload := importFixture(true)
	payload["keys"] = []map[string]any{
		{"name": "k1", "user": "alice", "token": "sk-legacy-plain",
			"service_models": []string{"missing"}}, // renamed:asserts-absence
	}
	resp, _ := runImport(t, srv, adminToken, payload)

	// 前六段可预演创建，密钥因下游名缺失记错误。
	if want := (importSummaryResp{Created: importFixtureItems - 1, Errors: 1}); resp.Summary != want {
		t.Fatalf("summary = %+v, want %+v (details=%+v)", resp.Summary, want, resp.Details)
	}
	if d := findDetail(t, resp, "key", model.DisplayTokenPrefix("sk-legacy-plain")); d.Action != "error" ||
		d.Message != "service model not found: missing" {
		t.Fatalf("key detail = %+v", d)
	}
}

// TestImportDryRunAcceptsDistinctServiceModelBindings 验证 dry_run 下一次新建多个下游名、
// 同一密钥绑定其中多个时不会被误判为重复绑定（预演阶段它们都还没有 ID）。
func TestImportDryRunAcceptsDistinctServiceModelBindings(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)

	payload := map[string]any{
		"dry_run": true,
		"service_models": []map[string]any{ // renamed:asserts-absence
			{"name": "chat-a", "routing_strategy": "decision"},
			{"name": "chat-b", "routing_strategy": "decision"},
		},
		"keys": []map[string]any{
			{"name": "k1", "user": "root", "token": "sk-two-bindings",
				"service_models": []string{"chat-a", "chat-b"}}, // renamed:asserts-absence
		},
	}
	resp, _ := runImport(t, srv, adminToken, payload)

	if want := (importSummaryResp{Created: 3}); resp.Summary != want {
		t.Fatalf("summary = %+v, want %+v (details=%+v)", resp.Summary, want, resp.Details)
	}
	if d := findDetail(t, resp, "key", model.DisplayTokenPrefix("sk-two-bindings")); d.Action != "created" {
		t.Fatalf("key detail = %+v, want created", d)
	}
}

// TestImportServiceModelValidation 验证导入与 POST /admin/service-models 共用同一校验口径：
// 缺策略名、缺 name、未知策略与非法策略配置都逐条报错且不落库。
func TestImportServiceModelValidation(t *testing.T) {
	withStrategies(t)
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()

	payload := map[string]any{
		"dry_run": false,
		"service_models": []map[string]any{ // renamed:asserts-absence
			{"name": "", "routing_strategy": "decision"},
			{"name": "no-strategy"},
			{"name": "unknown-strategy", "routing_strategy": "nope"},
			{"name": "bad-args", "routing_strategy": "decision", "routing_strategy_args": `{"x":1}`},
			{"name": "good", "routing_strategy": "decision",
				"routing_strategy_args": `{"decision_model_id":3}`},
		},
	}
	resp, _ := runImport(t, srv, adminToken, payload)

	if want := (importSummaryResp{Created: 1, Errors: 4}); resp.Summary != want {
		t.Fatalf("summary = %+v, want %+v (details=%+v)", resp.Summary, want, resp.Details)
	}
	for _, tc := range []struct{ ref, message string }{
		{"", "name is required"},
		{"no-strategy", "routing_strategy is required"},
		{"unknown-strategy", "unknown routing strategy: nope"},
		{"bad-args", "invalid config: unknown field x"},
	} {
		d := findDetail(t, resp, "service_model", tc.ref)
		if d.Action != "error" || d.Message != tc.message {
			t.Fatalf("ref %q detail = %+v, want error %q", tc.ref, d, tc.message)
		}
	}
	// 未被误导的合法条目才落库，且策略配置已规范化。
	services, err := store.ListServiceModels(ctx)
	if err != nil {
		t.Fatalf("ListServiceModels: %v", err)
	}
	if len(services) != 1 || services[0].Name != "good" {
		t.Fatalf("services = %+v, want only good", services)
	}
	if services[0].RoutingStrategyArgs != `{"decision_model_id":3}` {
		t.Fatalf("routing_strategy_args = %q", services[0].RoutingStrategyArgs)
	}
}

// TestImportKeyBindingsByNameKey 验证密钥按 name_key（归一化后的下游名）绑定：
// 大小写/分隔符不同的写法都能命中同一条下游名，未知名逐条报错。
func TestImportKeyBindingsByNameKey(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()

	payload := map[string]any{
		"dry_run": false,
		"service_models": []map[string]any{ // renamed:asserts-absence
			{"name": "Chat-A", "routing_strategy": "decision"},
		},
		"keys": []map[string]any{
			{"name": "k-by-key", "user": "root", "token": "sk-by-name-key",
				"service_models": []string{"chat-a"}}, // renamed:asserts-absence
			{"name": "k-by-upper", "user": "root", "token": "sk-by-name-upper",
				"service_models": []string{"CHAT/A"}}, // renamed:asserts-absence
			{"name": "k-missing", "user": "root", "token": "sk-by-name-missing",
				"service_models": []string{"chat-z"}}, // renamed:asserts-absence
		},
	}
	resp, _ := runImport(t, srv, adminToken, payload)

	// service_model 1 + key 2 创建，1 条密钥因下游名不存在报错。
	if want := (importSummaryResp{Created: 3, Errors: 1}); resp.Summary != want {
		t.Fatalf("summary = %+v, want %+v (details=%+v)", resp.Summary, want, resp.Details)
	}
	missing := findDetail(t, resp, "key", model.DisplayTokenPrefix("sk-by-name-missing"))
	if missing.Message != "service model not found: chat-z" {
		t.Fatalf("missing detail = %+v", missing)
	}

	services, err := store.ListServiceModels(ctx)
	if err != nil || len(services) != 1 {
		t.Fatalf("service models = %+v, err = %v", services, err)
	}
	if services[0].NameKey != "chat-a" {
		t.Fatalf("name_key = %q, want chat-a", services[0].NameKey)
	}
	for _, token := range []string{"sk-by-name-key", "sk-by-name-upper"} {
		key, err := store.GetAPIKeyByTokenHash(ctx, model.HashToken(token))
		if err != nil {
			t.Fatalf("query %s by hash: %v", token, err)
		}
		bound, err := store.ListKeyServiceModels(ctx, key.ID, false)
		if err != nil {
			t.Fatalf("ListKeyServiceModels: %v", err)
		}
		if len(bound) != 1 || bound[0].ID != services[0].ID {
			t.Fatalf("token %s bound = %+v, want the single service model", token, bound)
		}
	}
}

// TestImportTargetErrorsRecordAndContinue 验证关联边的三类非法引用（下游名/上游模型/
// 作用域）逐条报错且不影响其余条目。
func TestImportTargetErrorsRecordAndContinue(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()

	payload := importFixture(false)
	// 加第二个上游：作用域错误的行 ref 不含作用域，同一条上游无法在一个 payload 里
	// 表达两个不同的作用域错误（details.ref 会重合）。
	payload["provider_models"] = []map[string]any{ // renamed:asserts-absence
		{"provider": "mock", "model_id": "m1", "url": "http://upstream.example/v1",
			"credential": "cred-mock", "model_type": "openai-completions"},
		{"provider": "mock", "model_id": "m2", "url": "http://upstream.example/v1",
			"credential": "cred-mock", "model_type": "openai-completions"},
	}
	payload["targets"] = []map[string]any{
		{"service_model": "missing", "provider": "mock", "model_id": "m1"},
		{"service_model": "chat-a", "provider": "mock", "model_id": "missing"},
		{"service_model": "chat-a", "provider": "mock", "model_id": "m1", "scope": "user"},
		{"service_model": "chat-a", "provider": "mock", "model_id": "m2", "scope": "bogus"},
		// 合法边：非 global 作用域，ref 带作用域后缀。
		{"service_model": "chat-a", "provider": "mock", "model_id": "m1", "scope": "group", "scope_id": 7},
	}
	resp, _ := runImport(t, srv, adminToken, payload)

	// 显式创建 8 条（2 个上游 + 1 条合法边）+ 两个新建上游组各自动创建实例与候选边（4 条）。
	if want := (importSummaryResp{Created: 12, Errors: 4}); resp.Summary != want {
		t.Fatalf("summary = %+v, want %+v (details=%+v)", resp.Summary, want, resp.Details)
	}
	for _, tc := range []struct{ ref, message string }{
		{"missing", "service model not found: missing"},
		{"chat-a→mock/missing", "provider model not found: mock/missing"},
		{"chat-a→mock/m1", "router scope \"user\" requires a scope id"},
		{"chat-a→mock/m2", "invalid router scope \"bogus\""},
	} {
		d := findDetail(t, resp, "target", tc.ref)
		if d.Action != "error" || d.Message != tc.message {
			t.Fatalf("ref %q detail = %+v, want error %q", tc.ref, d, tc.message)
		}
	}

	services, err := store.ListServiceModels(ctx)
	if err != nil || len(services) != 3 {
		t.Fatalf("service models = %+v, err = %v", services, err)
	}
	chatA := findServiceModel(services, "chat-a")
	if chatA == nil {
		t.Fatalf("service models = %+v, want explicit chat-a", services)
	}
	targets, err := store.ListAIModelTargets(ctx, chatA.ID)
	if err != nil {
		t.Fatalf("ListAIModelTargets: %v", err)
	}
	if len(targets) != 1 || targets[0].Scope != model.RouterScopeGroup || targets[0].ScopeID != 7 {
		t.Fatalf("targets = %+v, want the single group-scoped edge", targets)
	}
}

// TestImport_ResponseNeverEchoesPlaintext 验证任意长度的 token 都以展示前缀呈现，明文绝不整串回显。
func TestImport_ResponseNeverEchoesPlaintext(t *testing.T) {
	srv, _, adminToken := newAdminServer(t)

	tokens := []string{"sk-short", "[REDACTED]", "[REDACTED]"}
	keys := make([]map[string]any, 0, len(tokens))
	for i, tok := range tokens {
		keys = append(keys, map[string]any{
			"name":           "k" + strconv.Itoa(i),
			"user":           "ghost", // 属主不存在 → 逐条记错误，token 已参与 ref 计算
			"token":          tok,
			"service_models": []string{"chat-a"}, // renamed:asserts-absence
		})
	}
	resp, raw := runImport(t, srv, adminToken, map[string]any{"dry_run": false, "keys": keys})

	if resp.Summary.Errors != len(tokens) {
		t.Fatalf("summary = %+v, want errors=%d", resp.Summary, len(tokens))
	}
	for _, tok := range tokens {
		if bytes.Contains(raw, []byte(tok)) {
			t.Fatalf("response body echoed token plaintext %q: %s", tok, raw)
		}
	}
	for _, d := range resp.Details {
		if d.Ref == "" {
			t.Fatalf("detail should carry display prefix ref: %+v", d)
		}
	}
}

// TestImport_MissingGroupReferenceRecordsError 验证用户引用的分组不存在时记错误且不中断。
func TestImport_MissingGroupReferenceRecordsError(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()

	payload := map[string]any{
		"dry_run":     false,
		"user_groups": []map[string]any{{"name": "g1"}},
		"users": []map[string]any{
			{"username": "bob", "role": "user", "group": "nope"},
			{"username": "alice", "role": "user", "group": "g1"},
		},
	}
	resp, _ := runImport(t, srv, adminToken, payload)

	if want := (importSummaryResp{Created: 2, Errors: 1}); resp.Summary != want {
		t.Fatalf("summary = %+v, want %+v", resp.Summary, want)
	}
	bad := findDetail(t, resp, "user", "bob")
	if bad.Action != "error" || bad.Message != "group not found: nope" {
		t.Fatalf("bob detail = %+v", bad)
	}
	if ok := findDetail(t, resp, "user", "alice"); ok.Action != "created" {
		t.Fatalf("alice detail = %+v, want created", ok)
	}
	users, _ := store.ListUsers(ctx)
	if findUserByName(users, "bob") != nil {
		t.Fatalf("user with missing reference should not persist")
	}
	if findUserByName(users, "alice") == nil {
		t.Fatalf("valid user alice should persist")
	}
}

// TestImport_BadKeyReferencesRecordErrorAndContinue 验证密钥的属主/下游名/重复绑定缺失时
// 逐条报错且不影响其他条目。
func TestImport_BadKeyReferencesRecordErrorAndContinue(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()

	payload := importFixture(false)
	payload["keys"] = []map[string]any{
		{"name": "ghost-owner", "user": "ghost", "token": "sk-ghost-owner-1",
			"service_models": []string{"chat-a"}}, // renamed:asserts-absence
		{"name": "bad-service-model", "user": "alice", "token": "sk-bad-sm-2",
			"service_models": []string{"missing"}}, // renamed:asserts-absence
		{"name": "dup-binding", "user": "alice", "token": "sk-dup-bind-3",
			"service_models": []string{"chat-a", "chat-a"}}, // renamed:asserts-absence
		{"name": "k1", "user": "alice", "token": "sk-legacy-plain",
			"service_models": []string{"chat-a"}}, // renamed:asserts-absence
	}
	resp, _ := runImport(t, srv, adminToken, payload)

	// 前六段 + 一条合法密钥创建；三条非法密钥记错误。
	if want := (importSummaryResp{Created: importFixtureItems, Errors: 3}); resp.Summary != want {
		t.Fatalf("summary = %+v, want %+v (details=%+v)", resp.Summary, want, resp.Details)
	}
	assertCounts(t, resp)

	for _, tc := range []struct{ token, message string }{
		{"sk-ghost-owner-1", "user not found: ghost"},
		{"sk-bad-sm-2", "service model not found: missing"},
		{"sk-dup-bind-3", "duplicate service model binding: chat-a"},
	} {
		d := findDetail(t, resp, "key", model.DisplayTokenPrefix(tc.token))
		if d.Action != "error" || d.Message != tc.message {
			t.Fatalf("token %s detail = %+v, want error %q", tc.token, d, tc.message)
		}
		if d.Ref == tc.token {
			t.Fatalf("details.ref echoed token plaintext: %q", d.Ref)
		}
	}
	// ref 为 token 展示前缀（首 8 位 + … + 末 4 位），绝不等于 token 明文。
	if d := findDetail(t, resp, "key", model.DisplayTokenPrefix("sk-legacy-plain")); d.Action != "created" {
		t.Fatalf("k1 detail = %+v, want created", d)
	}

	// 仅合法密钥落库。
	keys, _ := store.ListAPIKeys(ctx)
	if len(keys) != 1 {
		t.Fatalf("persisted key count = %d, want 1", len(keys))
	}
	if _, err := store.GetAPIKeyByTokenHash(ctx, model.HashToken("sk-legacy-plain")); err != nil {
		t.Fatalf("valid key should be found by hash: %v", err)
	}
}

// TestImport_InvalidQuotaRulesRecordsError 验证分组配额规则非法时记错误且不落库。
func TestImport_InvalidQuotaRulesRecordsError(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()

	payload := map[string]any{
		"dry_run": false,
		"user_groups": []map[string]any{
			{"name": "bad", "token_quota_rules": `[{"mode":"day","limit":-2}]`},
			{"name": "good", "token_quota_rules": `[]`},
		},
	}
	resp, _ := runImport(t, srv, adminToken, payload)

	if want := (importSummaryResp{Created: 1, Errors: 1}); resp.Summary != want {
		t.Fatalf("summary = %+v, want %+v", resp.Summary, want)
	}
	bad := findDetail(t, resp, "group", "bad")
	if bad.Action != "error" || bad.Message == "" {
		t.Fatalf("bad detail = %+v, want error", bad)
	}
	groups, _ := store.ListGroups(ctx)
	if findGroupByName(groups, "bad") != nil {
		t.Fatalf("group with invalid quota rules should not persist")
	}
	good := findGroupByName(groups, "good")
	if good == nil || good.TokenQuotaRules != "[]" {
		t.Fatalf("valid group with explicit unlimited should persist: %+v", good)
	}
}

// TestImport_AcceptsOpenAIResponsesModelType 验证导入路径接受第三种上游协议 openai-responses。
func TestImport_AcceptsOpenAIResponsesModelType(t *testing.T) {
	srv, store, adminToken := newAdminServer(t)
	ctx := context.Background()

	payload := map[string]any{
		"dry_run": false,
		"provider_models": []map[string]any{ // renamed:asserts-absence
			{
				"provider": "openai", "model_id": "gpt-5-responses", "model_name": "GPT-5",
				"url":        "https://upstream.example/v1",
				"model_type": "openai-responses", "quota_day": -1, "enabled": true,
			},
		},
	}
	resp, _ := runImport(t, srv, adminToken, payload)

	// openai/gpt-5-responses 自动创建路由实例与候选边，共 3 条 created。
	if want := (importSummaryResp{Created: 3}); resp.Summary != want {
		t.Fatalf("summary = %+v, want %+v", resp.Summary, want)
	}
	models, err := store.ListProviderModels(ctx)
	if err != nil || len(models) != 1 {
		t.Fatalf("responses model not persisted: models=%+v err=%v", models, err)
	}
	if models[0].ProtocolType != model.ModelTypeResponses {
		t.Fatalf("protocol_type = %q, want %q", models[0].ProtocolType, model.ModelTypeResponses)
	}
}

// TestImport_RequiresAdmin 验证导入端点在管理面鉴权内。
func TestImport_RequiresAdmin(t *testing.T) {
	srv, store := newTestServer(t)
	_, userToken := seedUser(t, store, "plain", model.RoleUser, true)

	status, body := doRequest(t, srv, http.MethodPost, "/admin/import", "", importFixture(true))
	assertStatus(t, status, http.StatusUnauthorized, body)

	status, body = doRequest(t, srv, http.MethodPost, "/admin/import", userToken, importFixture(true))
	assertStatus(t, status, http.StatusForbidden, body)
}
