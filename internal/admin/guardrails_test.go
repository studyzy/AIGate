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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode"

	"aigate/internal/admin"
	"aigate/internal/billing"
	"aigate/internal/guardrail"
	_ "aigate/internal/guardrail/httpguard" // 注册 http 类型（掩码回写用例走真实 http 配置）
	_ "aigate/internal/guardrail/keyword"   // 注册 keyword 类型（测试装配等价 main 的空导入）
	_ "aigate/internal/guardrail/llmjudge"  // 注册 llm_judge 类型（kind 配置 timeout 派生用例）
	"aigate/internal/guardrail/preset"
	"aigate/internal/httpx"
	"aigate/internal/model"
	"aigate/internal/protocol"
	"aigate/internal/provider"
)

// uncataloguedKind 是一个已注册但未收录进管理面能力表的类型，用于钉死
// 「按类型显式落 failure_mode，不依赖列默认值」的回退口径（Task 12/17 新增 kind 时会走到）。
type uncataloguedKind struct{}

func (uncataloguedKind) Name() string                   { return "admin-test-uncatalogued" }
func (uncataloguedKind) Validate(json.RawMessage) error { return nil }
func (uncataloguedKind) SupportsMask() bool             { return false }
func (uncataloguedKind) Evaluate(context.Context, *guardrail.EvalInput, json.RawMessage) (*guardrail.Verdict, error) {
	return &guardrail.Verdict{Action: guardrail.ActionAllow}, nil
}

// ---------------------------------------------------------------------------
// 夹具与响应结构
// ---------------------------------------------------------------------------

// newGuardrailServer 装配带真实护栏引擎的管理面服务；引擎只做一次同步 Reload，
// 不启动 TTL 刷新与运行记录写入器（测试不需要后台 goroutine）。
func newGuardrailServer(t *testing.T) (*httptest.Server, *model.Store, string, *guardrail.Engine) {
	t.Helper()
	store := newTestStore(t)
	eng := guardrail.NewEngine(store)
	if err := eng.Reload(context.Background()); err != nil {
		t.Fatalf("initial guardrail reload: %v", err)
	}
	mux := http.NewServeMux()
	admin.Register(mux, store, billing.NewStoreSource(store), nil, nil, eng)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	_, token := seedAdmin(t, store)
	return srv, store, token, eng
}

type guardrailBindingItem struct {
	ID          uint   `json:"id"`
	GuardrailID uint   `json:"guardrail_id"`
	Scope       string `json:"scope"`
	TargetID    uint   `json:"target_id"`
	Enabled     bool   `json:"enabled"`
}

type guardrailRuntimeItem struct {
	Invalid             bool   `json:"invalid"`
	LastError           string `json:"last_error"`
	EffectiveStreamMode string `json:"effective_stream_mode"`
	DowngradeReason     string `json:"downgrade_reason"`
}

type guardrailItem struct {
	ID              uint                   `json:"id"`
	Name            string                 `json:"name"`
	Kind            string                 `json:"kind"`
	Enabled         bool                   `json:"enabled"`
	EventHooks      []string               `json:"event_hooks"`
	Action          string                 `json:"action"`
	ActionEffective bool                   `json:"action_effective"`
	FailureMode     string                 `json:"failure_mode"`
	StreamMode      string                 `json:"stream_mode"`
	TimeoutMS       int                    `json:"timeout_ms"`
	Config          map[string]any         `json:"config"`
	Bindings        []guardrailBindingItem `json:"bindings"`
	Runtime         guardrailRuntimeItem   `json:"runtime"`
}

type guardrailListResp struct {
	Items []guardrailItem `json:"items"`
}

type guardrailBindingsResp struct {
	Bindings []guardrailBindingItem `json:"bindings"`
}

type guardrailResultItem struct {
	GuardrailName string   `json:"guardrail_name"`
	Kind          string   `json:"kind"`
	Action        string   `json:"action"`
	Reason        string   `json:"reason"`
	Categories    []string `json:"categories"`
	LatencyMS     int      `json:"latency_ms"`
}

type guardrailTestResp struct {
	Action  string                `json:"action"`
	Results []guardrailResultItem `json:"results"`
	Note    string                `json:"note"`
}

type guardrailRunItem struct {
	ID            uint            `json:"id"`
	RequestID     string          `json:"request_id"`
	GuardrailID   uint            `json:"guardrail_id"`
	GuardrailName string          `json:"guardrail_name"`
	Action        string          `json:"action"`
	Detail        json.RawMessage `json:"detail"`
}

type guardrailRunsResp struct {
	Runs     []guardrailRunItem `json:"runs"`
	Total    int64              `json:"total"`
	Page     int                `json:"page"`
	PageSize int                `json:"page_size"`
}

// keywordBody 返回一份合法的最小 keyword 创建请求（省略 enabled / failure_mode 等默认字段）。
func keywordBody(name string) map[string]any {
	return map[string]any{
		"name":        name,
		"kind":        "keyword",
		"event_hooks": []string{"pre_call"},
		"config": map[string]any{
			"words": []map[string]any{{"value": "forbidden", "action": "block"}},
		},
	}
}

// createGuardrail 经管理面创建护栏并返回创建响应。
func createGuardrail(t *testing.T, srv *httptest.Server, token string, body map[string]any) guardrailItem {
	t.Helper()
	status, raw := doRequest(t, srv, http.MethodPost, "/admin/guardrails", token, body)
	assertStatus(t, status, http.StatusCreated, raw)
	return mustDecode[guardrailItem](t, raw)
}

// ---------------------------------------------------------------------------
// Step 1: 写入校验
// ---------------------------------------------------------------------------

func TestCreateGuardrailValidation(t *testing.T) {
	srv, _, token, _ := newGuardrailServer(t)

	cases := []struct {
		name    string
		mutate  func(map[string]any)
		wantSub string
	}{
		{"empty name", func(b map[string]any) { b["name"] = "" }, "name"},
		{"name too long", func(b map[string]any) { b["name"] = strings.Repeat("x", 129) }, "name"},
		{"unknown kind", func(b map[string]any) { b["kind"] = "bogus" }, "unknown guardrail kind"},
		{"during_call rejected", func(b map[string]any) { b["event_hooks"] = []string{"during_call"} }, "v1"},
		{"empty event hooks", func(b map[string]any) { b["event_hooks"] = []string{} }, "event_hooks"},
		{"keyword action mask", func(b map[string]any) { b["action"] = "mask" }, "mask"},
		{"http action written", func(b map[string]any) {
			b["kind"] = "http"
			b["action"] = "block"
		}, "does not accept"},
		{"llm_judge failure_mode written", func(b map[string]any) {
			b["kind"] = "llm_judge"
			b["failure_mode"] = "fail_open"
		}, "does not accept"},
		{"keyword failure_mode fail_open", func(b map[string]any) { b["failure_mode"] = "fail_open" }, "fail_closed"},
		{"timeout too small", func(b map[string]any) { b["timeout_ms"] = 99 }, "timeout_ms"},
		{"timeout too large", func(b map[string]any) { b["timeout_ms"] = 60001 }, "timeout_ms"},
		{"bad stream mode", func(b map[string]any) { b["stream_mode"] = "replay" }, "stream_mode"},
		{"unknown config field", func(b map[string]any) {
			b["config"] = map[string]any{
				"words":   []map[string]any{{"value": "forbidden", "action": "block"}},
				"unknown": true,
			}
		}, "unknown field"},
		{"unknown top-level field", func(b map[string]any) { b["unknown"] = true }, "unknown field"},
		{"http url points at data plane", func(b map[string]any) {
			b["kind"] = "http"
			b["config"] = map[string]any{"url": "http://127.0.0.1:8080/v1/chat/completions"}
		}, "/v1/"},
		{"http url double slash data plane", func(b map[string]any) {
			b["kind"] = "http"
			b["config"] = map[string]any{"url": "http://127.0.0.1:8080//v1/chat/completions"}
		}, "/v1/"},
		{"http url dot segment data plane", func(b map[string]any) {
			b["kind"] = "http"
			b["config"] = map[string]any{"url": "http://127.0.0.1:8080/foo/../v1/chat/completions"}
		}, "/v1/"},
		{"http url encoded dot segment data plane", func(b map[string]any) {
			b["kind"] = "http"
			b["config"] = map[string]any{"url": "http://127.0.0.1:8080/foo/%2e%2e/v1/chat/completions"}
		}, "/v1/"},
		{"http credential missing", func(b map[string]any) {
			b["kind"] = "http"
			b["config"] = map[string]any{"url": "https://upstream.example/check", "credential_id": 9999}
		}, "credential"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := keywordBody("invalid-" + strings.ReplaceAll(tc.name, " ", "-"))
			tc.mutate(body)
			status, raw := doRequest(t, srv, http.MethodPost, "/admin/guardrails", token, body)
			assertStatus(t, status, http.StatusBadRequest, raw)
			msg := decodeError(t, raw).Error.Message
			if !strings.Contains(msg, tc.wantSub) {
				t.Fatalf("error message %q does not contain %q", msg, tc.wantSub)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Step 2: enabled 显式落库 + 写后 Reload
// ---------------------------------------------------------------------------

func TestCreateGuardrailPersistsEnabledAndReloads(t *testing.T) {
	srv, store, token, eng := newGuardrailServer(t)

	// enabled 未传：列已无 GORM 默认值，必须由管理面显式解析并落库。
	created := createGuardrail(t, srv, token, keywordBody("default-enabled"))
	if !created.Enabled {
		t.Fatal("enabled omitted want true")
	}
	if created.FailureMode != "fail_closed" {
		t.Errorf("failure_mode = %q, want fail_closed", created.FailureMode)
	}
	if created.Action != "block" || created.ActionEffective {
		t.Errorf("action = %q effective = %v, want block / false", created.Action, created.ActionEffective)
	}
	if created.TimeoutMS != 5000 || created.StreamMode != "observe" {
		t.Errorf("timeout_ms = %d stream_mode = %q, want 5000 / observe", created.TimeoutMS, created.StreamMode)
	}
	row, err := store.GetGuardrailByName(context.Background(), "default-enabled")
	if err != nil {
		t.Fatalf("read stored guardrail: %v", err)
	}
	if !row.Enabled {
		t.Error("stored enabled = false, want true")
	}
	if row.FailureMode != "fail_closed" {
		t.Errorf("stored failure_mode = %q, want fail_closed (must not rely on column default)", row.FailureMode)
	}
	if st := eng.RuntimeState(created.ID); st.Invalid {
		t.Errorf("runtime invalid after create: %s", st.LastError)
	}

	// 写成功后必须同步 Reload：/test 立刻能看到刚创建的护栏（否则要等 30s TTL）。
	status, raw := doRequest(t, srv, http.MethodPost,
		"/admin/guardrails/"+itoa(created.ID)+"/test", token,
		map[string]any{"texts": []string{"forbidden"}})
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[guardrailTestResp](t, raw).Action; got != "block" {
		t.Errorf("test action = %q, want block (engine must reload after create)", got)
	}

	// 显式 false 也必须落库（无 default 标签，不能靠「零值补偿 UPDATE」）。
	disabledBody := keywordBody("explicit-disabled")
	disabledBody["enabled"] = false
	disabled := createGuardrail(t, srv, token, disabledBody)
	if disabled.Enabled {
		t.Error("explicit enabled=false was not honored")
	}
	stored, err := store.GetGuardrailByName(context.Background(), "explicit-disabled")
	if err != nil {
		t.Fatalf("read disabled guardrail: %v", err)
	}
	if stored.Enabled {
		t.Error("stored enabled=true, want false")
	}
	// 停用护栏仍可在测试面板试跑。
	status, raw = doRequest(t, srv, http.MethodPost,
		"/admin/guardrails/"+itoa(disabled.ID)+"/test", token,
		map[string]any{"texts": []string{"forbidden"}})
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[guardrailTestResp](t, raw).Action; got != "block" {
		t.Errorf("disabled guardrail test action = %q, want block", got)
	}
}

// ---------------------------------------------------------------------------
// Step 3: CRUD 往返
// ---------------------------------------------------------------------------

func TestGuardrailCRUDRoundTrip(t *testing.T) {
	srv, store, token, eng := newGuardrailServer(t)
	created := createGuardrail(t, srv, token, keywordBody("round-trip"))

	status, raw := doRequest(t, srv, http.MethodGet, "/admin/guardrails", token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	list := mustDecode[guardrailListResp](t, raw)
	if len(list.Items) != 1 || list.Items[0].ID != created.ID {
		t.Fatalf("list items = %+v, want one with id %d", list.Items, created.ID)
	}
	if list.Items[0].Runtime.EffectiveStreamMode != "observe" {
		t.Errorf("runtime.effective_stream_mode = %q, want observe", list.Items[0].Runtime.EffectiveStreamMode)
	}

	status, raw = doRequest(t, srv, http.MethodGet, "/admin/guardrails/"+itoa(created.ID), token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	detail := mustDecode[guardrailItem](t, raw)
	if detail.Config == nil || detail.Config["words"] == nil {
		t.Errorf("detail config missing words: %v", detail.Config)
	}

	// 局部更新：只传 enabled=false、timeout_ms 与新配置，其余字段保持。
	status, raw = doRequest(t, srv, http.MethodPut, "/admin/guardrails/"+itoa(created.ID), token,
		map[string]any{
			"enabled": false, "timeout_ms": 1200,
			"config": map[string]any{
				"words": []map[string]any{{"value": "changed", "action": "block"}},
			},
		})
	assertStatus(t, status, http.StatusOK, raw)
	updated := mustDecode[guardrailItem](t, raw)
	if updated.Enabled || updated.TimeoutMS != 1200 {
		t.Errorf("updated = %+v, want enabled=false timeout_ms=1200", updated)
	}
	if updated.Name != "round-trip" || updated.FailureMode != "fail_closed" {
		t.Errorf("partial update changed other fields: %+v", updated)
	}
	stored, err := store.GetGuardrail(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("read updated guardrail: %v", err)
	}
	if stored.Enabled || stored.TimeoutMS != 1200 {
		t.Errorf("stored = %+v, want enabled=false timeout_ms=1200", stored)
	}
	if st := eng.RuntimeState(created.ID); st.Invalid {
		t.Errorf("runtime invalid after update: %s", st.LastError)
	}
	// 更新后也必须 Reload：测试面板立刻看到新配置。
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/guardrails/"+itoa(created.ID)+"/test", token,
		map[string]any{"texts": []string{"changed"}})
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[guardrailTestResp](t, raw).Action; got != "block" {
		t.Errorf("test action after update = %q, want block (engine must reload after update)", got)
	}

	status, raw = doRequest(t, srv, http.MethodDelete, "/admin/guardrails/"+itoa(created.ID), token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if _, err := store.GetGuardrail(context.Background(), created.ID); !model.IsNotFound(err) {
		t.Errorf("guardrail still exists after delete: %v", err)
	}
	// 删除后也必须 Reload：旧快照里的护栏不应还能试跑。
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/guardrails/"+itoa(created.ID)+"/test", token,
		map[string]any{"texts": []string{"changed"}})
	assertStatus(t, status, http.StatusServiceUnavailable, raw)
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/guardrails/"+itoa(created.ID), token, nil)
	assertStatus(t, status, http.StatusNotFound, raw)
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/guardrails/0", token, nil)
	assertStatus(t, status, http.StatusBadRequest, raw)
}

func TestGuardrailBindingsReplaceAndCleanup(t *testing.T) {
	srv, store, token, _ := newGuardrailServer(t)
	created := createGuardrail(t, srv, token, keywordBody("bind-me"))
	// scope=model 的 target_id 是 ai_model 的 down 行 id（裁决 37），
	// 不是 /admin/provider-models 建出的上游模型 ID。
	svc := &model.AIModel{ModelType: model.AIModelKindDown, Name: "bound-downstream", Enabled: true}
	if err := store.CreateServiceModel(context.Background(), svc); err != nil {
		t.Fatalf("create service model: %v", err)
	}
	modelID := svc.ID
	ownerID := seedOwner(t, store)
	key := createKey(t, srv, token, ownerID, nil)

	path := "/admin/guardrails/" + itoa(created.ID) + "/bindings"
	bindings := []map[string]any{
		{"scope": "site", "target_id": 0, "enabled": true},
		{"scope": "model", "target_id": modelID},
		{"scope": "key", "target_id": key.ID, "enabled": false},
	}
	status, raw := doRequest(t, srv, http.MethodPut, path, token, map[string]any{"bindings": bindings})
	assertStatus(t, status, http.StatusOK, raw)
	got := mustDecode[guardrailBindingsResp](t, raw)
	if len(got.Bindings) != 3 {
		t.Fatalf("bindings = %+v, want 3", got.Bindings)
	}
	if got.Bindings[0].Scope != "site" || !got.Bindings[0].Enabled {
		t.Errorf("site binding = %+v, want enabled", got.Bindings[0])
	}
	if got.Bindings[2].Enabled {
		t.Error("key binding enabled=false was not honored")
	}
	status, raw = doRequest(t, srv, http.MethodGet, path, token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if rows := mustDecode[guardrailBindingsResp](t, raw).Bindings; len(rows) != 3 {
		t.Errorf("GET bindings = %+v, want 3", rows)
	}

	// 整体替换：旧绑定必须消失。
	status, raw = doRequest(t, srv, http.MethodPut, path, token,
		map[string]any{"bindings": []map[string]any{{"scope": "site"}}})
	assertStatus(t, status, http.StatusOK, raw)
	rows, err := store.ListGuardrailBindings(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list bindings: %v", err)
	}
	if len(rows) != 1 || rows[0].Scope != "site" || rows[0].TargetID != 0 {
		t.Errorf("bindings after replace = %+v, want one site binding", rows)
	}

	bad := []struct {
		name    string
		payload map[string]any
	}{
		{"bad scope", map[string]any{"bindings": []map[string]any{{"scope": "team"}}}},
		{"site with target", map[string]any{"bindings": []map[string]any{{"scope": "site", "target_id": 1}}}},
		{"model without target", map[string]any{"bindings": []map[string]any{{"scope": "model"}}}},
		{"missing model target", map[string]any{"bindings": []map[string]any{{"scope": "model", "target_id": 9999}}}},
		{"duplicate", map[string]any{"bindings": []map[string]any{{"scope": "site"}, {"scope": "site"}}}},
	}
	for _, tc := range bad {
		status, raw = doRequest(t, srv, http.MethodPut, path, token, tc.payload)
		assertStatus(t, status, http.StatusBadRequest, raw)
	}
	// 失败后原有绑定保持不变（事务内校验）。
	rows, err = store.ListGuardrailBindings(context.Background(), created.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("bindings changed after failed replace: %+v, err %v", rows, err)
	}

	status, raw = doRequest(t, srv, http.MethodDelete, "/admin/guardrails/"+itoa(created.ID), token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	rows, err = store.ListGuardrailBindings(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list bindings after delete: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("bindings not cleaned on delete: %+v", rows)
	}
}

// ---------------------------------------------------------------------------
// 测试面板、错误映射
// ---------------------------------------------------------------------------

func TestGuardrailTestEndpoint(t *testing.T) {
	srv, store, token, eng := newGuardrailServer(t)
	body := keywordBody("test-panel")
	body["event_hooks"] = []string{"post_call"} // 故意不含 pre_call
	created := createGuardrail(t, srv, token, body)
	path := "/admin/guardrails/" + itoa(created.ID) + "/test"

	status, raw := doRequest(t, srv, http.MethodPost, path, token, map[string]any{
		"texts":    []string{"forbidden"},
		"metadata": map[string]any{"model": "gpt-4o", "stage": "pre_call"},
	})
	assertStatus(t, status, http.StatusOK, raw)
	resp := mustDecode[guardrailTestResp](t, raw)
	if resp.Action != "block" || len(resp.Results) != 1 {
		t.Fatalf("test response = %+v, want block with one result", resp)
	}
	if resp.Results[0].GuardrailName != "test-panel" || resp.Results[0].Kind != "keyword" {
		t.Errorf("result = %+v", resp.Results[0])
	}
	if !strings.Contains(strings.ToLower(resp.Note), "event_hooks") {
		t.Errorf("test response must state it is not restricted by event_hooks: %q", resp.Note)
	}

	// 测试接口不写 guardrail_runs。
	runs, _, err := store.ListGuardrailRuns(context.Background(), model.GuardrailRunQuery{})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 0 {
		t.Errorf("test endpoint wrote %d run rows, want 0", len(runs))
	}
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/guardrail-runs", token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[guardrailRunsResp](t, raw).Total; got != 0 {
		t.Errorf("runs total = %d, want 0", got)
	}

	status, raw = doRequest(t, srv, http.MethodPost, path, token, map[string]any{"texts": []string{}})
	assertStatus(t, status, http.StatusBadRequest, raw)

	// 快照里配置无效的护栏 → ErrGuardrailUnavailable → 503（不允许静默跳过）。
	invalid := &model.Guardrail{
		Name: "invalid-config", Kind: "keyword", Enabled: true,
		EventHooks: `["pre_call"]`, Action: "block", FailureMode: "fail_closed",
		StreamMode: "observe", TimeoutMS: 3000, Config: `{}`,
	}
	if err := store.CreateGuardrail(context.Background(), invalid); err != nil {
		t.Fatalf("create invalid guardrail: %v", err)
	}
	if err := eng.Reload(context.Background()); err != nil {
		t.Fatalf("reload engine: %v", err)
	}
	if st := eng.RuntimeState(invalid.ID); !st.Invalid {
		t.Fatal("invalid config should be marked invalid in runtime state")
	}
	status, raw = doRequest(t, srv, http.MethodPost,
		"/admin/guardrails/"+itoa(invalid.ID)+"/test", token,
		map[string]any{"texts": []string{"forbidden"}})
	assertStatus(t, status, http.StatusServiceUnavailable, raw)

	// 未加载的护栏 → ErrGuardrailUnavailable → 503。
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/guardrails/99999/test", token,
		map[string]any{"texts": []string{"forbidden"}})
	assertStatus(t, status, http.StatusServiceUnavailable, raw)
	if msg := decodeError(t, raw).Error.Message; !strings.Contains(msg, "not loaded") {
		t.Errorf("503 message = %q, want guardrail unavailable detail", msg)
	}
}

// TestGuardrailErrorStatusMapping 钉死三个哨兵的 HTTP 映射（含包装错误）。
func TestGuardrailErrorStatusMapping(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{guardrail.ErrUnknownGuardrail, http.StatusBadRequest},
		{fmt.Errorf("wrapped: %w", guardrail.ErrUnknownGuardrail), http.StatusBadRequest},
		{guardrail.ErrInvalidConfig, http.StatusBadRequest},
		{fmt.Errorf("wrapped: %w", guardrail.ErrInvalidConfig), http.StatusBadRequest},
		{guardrail.ErrGuardrailUnavailable, http.StatusServiceUnavailable},
		{fmt.Errorf("wrapped: %w", guardrail.ErrGuardrailUnavailable), http.StatusServiceUnavailable},
		{errors.New("boom"), http.StatusInternalServerError},
		{nil, http.StatusInternalServerError},
	}
	for _, tc := range cases {
		if got := admin.GuardrailErrorStatus(tc.err); got != tc.want {
			t.Errorf("GuardrailErrorStatus(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// 能力表与预置库
// ---------------------------------------------------------------------------

func TestGuardrailKindsAndPresets(t *testing.T) {
	srv, _, token, _ := newGuardrailServer(t)

	status, raw := doRequest(t, srv, http.MethodGet, "/admin/guardrails/kinds", token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	var kinds struct {
		Items []struct {
			Name               string   `json:"name"`
			Actions            []string `json:"actions"`
			SupportsMask       bool     `json:"supports_mask"`
			Events             []string `json:"events"`
			FailureModes       []string `json:"failure_modes"`
			DefaultFailureMode string   `json:"default_failure_mode"`
			BufferOK           bool     `json:"buffer_ok"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &kinds); err != nil {
		t.Fatalf("decode kinds: %v", err)
	}
	names := make([]string, 0, len(kinds.Items))
	for _, k := range kinds.Items {
		names = append(names, k.Name)
	}
	if !sort.StringsAreSorted(names) {
		t.Errorf("kinds not sorted: %v", names)
	}
	want := guardrail.Registered()
	if len(names) != len(want) {
		t.Fatalf("kinds = %v, want registered %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("kinds = %v, want registered %v", names, want)
		}
	}
	for _, k := range kinds.Items {
		if k.Name != "keyword" {
			continue
		}
		if !k.SupportsMask || k.BufferOK || k.DefaultFailureMode != "fail_closed" {
			t.Errorf("keyword capability = %+v", k)
		}
		if len(k.Actions) == 0 || len(k.Events) != 3 || len(k.FailureModes) != 1 {
			t.Errorf("keyword capability lists = %+v", k)
		}
	}

	status, raw = doRequest(t, srv, http.MethodGet, "/admin/guardrails/presets", token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	var presets struct {
		Items []struct {
			Name          string `json:"name"`
			Category      string `json:"category"`
			Description   string `json:"description"`
			Embedded      bool   `json:"embedded"`
			Contextual    bool   `json:"contextual"`
			DefaultAction string `json:"default_action"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &presets); err != nil {
		t.Fatalf("decode presets: %v", err)
	}
	if len(presets.Items) < 80 {
		t.Fatalf("presets count = %d, want >= 80", len(presets.Items))
	}
	// description / contextual 取自 patterns.json：description 原文逐条对齐，
	// contextual 恰好覆盖 21 条带 keyword_pattern 的上下文约束型。
	patternsRaw, err := os.ReadFile("../../internal/guardrail/preset/data/patterns.json")
	if err != nil {
		t.Fatalf("read patterns.json: %v", err)
	}
	var patterns struct {
		Patterns []struct {
			Name           string `json:"name"`
			Description    string `json:"description"`
			KeywordPattern string `json:"keyword_pattern"`
		} `json:"patterns"`
	}
	if err := json.Unmarshal(patternsRaw, &patterns); err != nil {
		t.Fatalf("decode patterns.json: %v", err)
	}
	wantDescription := make(map[string]string, len(patterns.Patterns))
	wantContextual := make(map[string]bool, len(patterns.Patterns))
	wantContextualCount := 0
	for _, p := range patterns.Patterns {
		wantDescription[p.Name] = p.Description
		wantContextual[p.Name] = p.KeywordPattern != ""
		if p.KeywordPattern != "" {
			wantContextualCount++
		}
	}
	wantNames := preset.Names()
	if len(presets.Items) != len(wantNames) {
		t.Fatalf("presets count = %d, want %d (preset.Names())", len(presets.Items), len(wantNames))
	}
	presetNames := make([]string, 0, len(presets.Items))
	withAction := 0
	contextual := 0
	for i, p := range presets.Items {
		presetNames = append(presetNames, p.Name)
		if !p.Embedded || p.Category == "" {
			t.Errorf("preset %q missing embedded/category", p.Name)
		}
		if p.Name != wantNames[i] {
			t.Errorf("presets[%d].Name = %q, want %q (preset.Names())", i, p.Name, wantNames[i])
		}
		if p.Description == "" || p.Description != wantDescription[p.Name] {
			t.Errorf("preset %q description = %q, want %q (patterns.json)",
				p.Name, p.Description, wantDescription[p.Name])
		}
		if p.Contextual != wantContextual[p.Name] {
			t.Errorf("preset %q contextual = %v, want %v (keyword_pattern)",
				p.Name, p.Contextual, wantContextual[p.Name])
		}
		if p.Contextual {
			contextual++
		}
		if p.DefaultAction != "" {
			withAction++
		}
	}
	if contextual != 21 || wantContextualCount != 21 {
		t.Errorf("contextual = %d, want 21 (patterns.json 声明 %d 条)", contextual, wantContextualCount)
	}
	if !sort.StringsAreSorted(presetNames) {
		t.Error("presets not sorted")
	}
	if withAction != 9 {
		t.Errorf("presets with default action = %d, want 9", withAction)
	}
}

// ---------------------------------------------------------------------------
// 运行记录查询
// ---------------------------------------------------------------------------

func TestGuardrailRunsQuery(t *testing.T) {
	srv, store, token, _ := newGuardrailServer(t)
	created := createGuardrail(t, srv, token, keywordBody("run-source"))
	base := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < 3; i++ {
		run := &model.GuardrailRun{
			RequestID:     fmt.Sprintf("req-%d", i),
			GuardrailID:   created.ID,
			GuardrailName: "run-source",
			Kind:          "keyword",
			Stage:         "pre_call",
			Action:        "block",
			Detail:        `{"rule":"r1"}`,
			CreatedAt:     base.Add(time.Duration(i) * time.Minute),
		}
		if err := store.CreateGuardrailRun(context.Background(), run); err != nil {
			t.Fatalf("create run: %v", err)
		}
	}
	other := &model.GuardrailRun{
		RequestID: "other", GuardrailID: created.ID + 1, GuardrailName: "other",
		Kind: "keyword", Stage: "post_call", Action: "allow", Detail: `{}`,
		CreatedAt: base.Add(10 * time.Minute),
	}
	if err := store.CreateGuardrailRun(context.Background(), other); err != nil {
		t.Fatalf("create other run: %v", err)
	}

	// 过滤 + 分页（page=2, page_size=2 → 倒序里取第 3、4 条）。
	status, raw := doRequest(t, srv, http.MethodGet,
		"/admin/guardrail-runs?guardrail_id="+itoa(created.ID)+"&page=1&page_size=2", token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	page := mustDecode[guardrailRunsResp](t, raw)
	if page.Total != 3 || page.Page != 1 || page.PageSize != 2 || len(page.Runs) != 2 {
		t.Fatalf("page = %+v", page)
	}
	if page.Runs[0].RequestID != "req-2" {
		t.Errorf("runs not sorted by created_at desc: %+v", page.Runs)
	}
	status, raw = doRequest(t, srv, http.MethodGet,
		"/admin/guardrail-runs?guardrail_id="+itoa(created.ID)+"&page=2&page_size=2", token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	if second := mustDecode[guardrailRunsResp](t, raw); len(second.Runs) != 1 || second.Runs[0].RequestID != "req-0" {
		t.Errorf("second page = %+v", second)
	}

	// action / request_id / 时间范围过滤。
	for _, path := range []string{
		"/admin/guardrail-runs?action=allow",
		"/admin/guardrail-runs?request_id=req-1",
		"/admin/guardrail-runs?start=" + base.Add(-time.Minute).Format(time.RFC3339) +
			"&end=" + base.Add(time.Minute).Format(time.RFC3339),
	} {
		status, raw = doRequest(t, srv, http.MethodGet, path, token, nil)
		assertStatus(t, status, http.StatusOK, raw)
		if got := mustDecode[guardrailRunsResp](t, raw).Total; got != 1 {
			t.Errorf("%s total = %d, want 1", path, got)
		}
	}
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/guardrail-runs?page=abc", token, nil)
	assertStatus(t, status, http.StatusBadRequest, raw)

	// 详情：detail 以 JSON 对象返回。
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/guardrail-runs/"+itoa(page.Runs[0].ID), token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	var detail guardrailRunItem
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("decode run detail: %v", err)
	}
	if detail.ID != page.Runs[0].ID || string(detail.Detail) != `{"rule":"r1"}` {
		t.Errorf("run detail = %+v", detail)
	}
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/guardrail-runs/999999", token, nil)
	assertStatus(t, status, http.StatusNotFound, raw)
}

// 未装配引擎时，管理面仍可读写护栏，测试面板按 503 明确拒绝。
func TestGuardrailEndpointsWithoutEngine(t *testing.T) {
	store := newTestStore(t)
	mux := http.NewServeMux()
	admin.Register(mux, store, billing.NewStoreSource(store), nil, nil, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	_, token := seedAdmin(t, store)

	created := createGuardrail(t, srv, token, keywordBody("no-engine"))
	status, raw := doRequest(t, srv, http.MethodGet, "/admin/guardrails", token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/guardrails/"+itoa(created.ID)+"/test", token,
		map[string]any{"texts": []string{"forbidden"}})
	assertStatus(t, status, http.StatusServiceUnavailable, raw)
}

// TestGuardrailUpdateWithInvalidBindingsReloadsSnapshot 覆盖审查 Important #1：
// PUT /{id} 带非法 bindings 时护栏行已落库，必须显式说明部分成功，且本实例快照
// 必须立刻跟上 DB（否则最长 30 秒 TTL 内 DB 与运行态不一致）。
func TestGuardrailUpdateWithInvalidBindingsReloadsSnapshot(t *testing.T) {
	srv, store, token, _ := newGuardrailServer(t)
	created := createGuardrail(t, srv, token, keywordBody("partial-success"))

	status, raw := doRequest(t, srv, http.MethodPut, "/admin/guardrails/"+itoa(created.ID), token,
		map[string]any{
			"config": map[string]any{
				"words": []map[string]any{{"value": "fresh", "action": "block"}},
			},
			"bindings": []map[string]any{{"scope": "bogus"}},
		})
	assertStatus(t, status, http.StatusBadRequest, raw)
	if msg := decodeError(t, raw).Error.Message; !strings.Contains(msg, "guardrail saved, but bindings") {
		t.Errorf("partial success must be explicit, got %q", msg)
	}

	// DB 行已改：快照必须同步，测试面板立刻看到新配置、看不到旧配置。
	row, err := store.GetGuardrail(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("read guardrail: %v", err)
	}
	if !strings.Contains(row.Config, "fresh") {
		t.Fatalf("stored config = %q, want fresh", row.Config)
	}
	path := "/admin/guardrails/" + itoa(created.ID) + "/test"
	status, raw = doRequest(t, srv, http.MethodPost, path, token, map[string]any{"texts": []string{"fresh"}})
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[guardrailTestResp](t, raw).Action; got != "block" {
		t.Errorf("test action for fresh = %q, want block (snapshot must match DB)", got)
	}
	status, raw = doRequest(t, srv, http.MethodPost, path, token, map[string]any{"texts": []string{"forbidden"}})
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[guardrailTestResp](t, raw).Action; got != "allow" {
		t.Errorf("test action for old keyword = %q, want allow", got)
	}
	bindings, err := store.ListGuardrailBindings(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("list bindings: %v", err)
	}
	if len(bindings) != 0 {
		t.Errorf("failed binding replacement leaked rows: %+v", bindings)
	}
}

// TestUncataloguedKindFailureModeIsExplicit 覆盖审查 Minor #3：能力表未收录的已注册类型
// 也要按回退能力显式落 failure_mode，并拒绝非法取值。
func TestUncataloguedKindFailureModeIsExplicit(t *testing.T) {
	guardrail.Register((uncataloguedKind{}).Name(), func(*guardrail.Deps) guardrail.Kind { return uncataloguedKind{} })
	srv, store, token, _ := newGuardrailServer(t)

	body := map[string]any{
		"name": "uncatalogued", "kind": (uncataloguedKind{}).Name(),
		"event_hooks": []string{"pre_call"}, "config": map[string]any{},
	}
	created := createGuardrail(t, srv, token, body)
	if created.FailureMode == "" {
		t.Error("failure_mode empty in response, want explicit default")
	}
	row, err := store.GetGuardrailByName(context.Background(), "uncatalogued")
	if err != nil {
		t.Fatalf("read stored guardrail: %v", err)
	}
	if row.FailureMode == "" {
		t.Error("failure_mode empty in DB, must not rely on column default")
	}

	body["name"] = "uncatalogued-invalid"
	body["failure_mode"] = "nonsense"
	status, raw := doRequest(t, srv, http.MethodPost, "/admin/guardrails", token, body)
	assertStatus(t, status, http.StatusBadRequest, raw)

	// /kinds 的回退能力与写入口径一致。
	status, raw = doRequest(t, srv, http.MethodGet, "/admin/guardrails/kinds", token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	var kinds struct {
		Items []struct {
			Name               string `json:"name"`
			DefaultFailureMode string `json:"default_failure_mode"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &kinds); err != nil {
		t.Fatalf("decode kinds: %v", err)
	}
	for _, k := range kinds.Items {
		if k.Name != (uncataloguedKind{}).Name() {
			continue
		}
		if k.DefaultFailureMode != created.FailureMode {
			t.Errorf("kinds default_failure_mode = %q, write path = %q", k.DefaultFailureMode, created.FailureMode)
		}
	}
}

var _ = httpx.ErrorBody{}

// ---------------------------------------------------------------------------
// 模板路由（Task 22）：经 Register + httptest 走真实 mux
// ---------------------------------------------------------------------------

type templateSummaryItem struct {
	ID                 string   `json:"id"`
	Title              string   `json:"title"`
	Description        string   `json:"description"`
	Complexity         string   `json:"complexity"`
	Tags               []string `json:"tags"`
	DefinitionCount    int      `json:"definition_count"`
	RequiresParameters bool     `json:"requires_parameters"`
	Available          bool     `json:"available"`
}

type templateSkippedItem struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

type templateInstantiateResp struct {
	Created []string              `json:"created"`
	Skipped []templateSkippedItem `json:"skipped"`
	Note    string                `json:"note"`
}

func containsHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// TestGuardrailTemplateListLang 证明 lang=zh-CN 返回中文卡片字段，其他值回退英文。
func TestGuardrailTemplateListLang(t *testing.T) {
	srv, _, token, _ := newGuardrailServer(t)

	status, raw := doRequest(t, srv, http.MethodGet, "/admin/guardrails/templates?lang=zh-CN", token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	zh := mustDecode[struct {
		Items []templateSummaryItem `json:"items"`
	}](t, raw)
	if len(zh.Items) != 16 {
		t.Fatalf("zh templates = %d, want 16", len(zh.Items))
	}
	for _, it := range zh.Items {
		if !containsHan(it.Title) || !containsHan(it.Description) || !containsHan(it.Complexity) {
			t.Errorf("%s 未按 zh-CN 返回中文字段: %+v", it.ID, it)
		}
		for _, tag := range it.Tags {
			if !containsHan(tag) {
				t.Errorf("%s 标签未中文化: %q", it.ID, tag)
			}
		}
	}

	for _, path := range []string{
		"/admin/guardrails/templates",
		"/admin/guardrails/templates?lang=en",
		"/admin/guardrails/templates?lang=fr",
	} {
		status, raw = doRequest(t, srv, http.MethodGet, path, token, nil)
		assertStatus(t, status, http.StatusOK, raw)
		en := mustDecode[struct {
			Items []templateSummaryItem `json:"items"`
		}](t, raw)
		for _, it := range en.Items {
			if it.ID == "baseline-pii-protection" && it.Title != "Baseline PII Protection" {
				t.Errorf("%s baseline title = %q, want English", path, it.Title)
			}
		}
	}

	// 用中文查询模板列表后实例化仍按英文模板的定义执行。
	status, raw = doRequest(t, srv, http.MethodPost,
		"/admin/guardrails/templates/baseline-pii-protection/instantiate", token,
		map[string]any{"name_prefix": "lang-"})
	assertStatus(t, status, http.StatusOK, raw)
	inst := mustDecode[templateInstantiateResp](t, raw)
	if len(inst.Created) != 3 || len(inst.Skipped) != 0 {
		t.Fatalf("created=%v skipped=%v", inst.Created, inst.Skipped)
	}
}

// TestGuardrailTemplateRoutesRegistered 证明两个模板路由真的注册了且不被
// /admin/guardrails/{id} 通配吃掉，实例化后引擎快照同步刷新。
func TestGuardrailTemplateRoutesRegistered(t *testing.T) {
	srv, store, token, _ := newGuardrailServer(t)

	status, raw := doRequest(t, srv, http.MethodGet, "/admin/guardrails/templates", token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	list := mustDecode[struct {
		Items []templateSummaryItem `json:"items"`
	}](t, raw)
	if len(list.Items) != 16 {
		t.Fatalf("templates = %d, want 16", len(list.Items))
	}
	var unavailable, parameterized int
	for _, it := range list.Items {
		if !it.Available {
			unavailable++
		}
		if it.RequiresParameters {
			parameterized++
		}
	}
	if unavailable != 1 || parameterized != 2 {
		t.Errorf("unavailable=%d parameterized=%d, want 1/2", unavailable, parameterized)
	}

	status, raw = doRequest(t, srv, http.MethodPost,
		"/admin/guardrails/templates/baseline-pii-protection/instantiate", token,
		map[string]any{"name_prefix": "tpl-"})
	assertStatus(t, status, http.StatusOK, raw)
	got := mustDecode[templateInstantiateResp](t, raw)
	if len(got.Created) != 3 || len(got.Skipped) != 0 {
		t.Fatalf("created=%v skipped=%v", got.Created, got.Skipped)
	}
	if !strings.Contains(got.Note, "rolled back") {
		t.Errorf("UI note missing rollback hint: %q", got.Note)
	}

	rows, err := store.ListGuardrails(context.Background())
	if err != nil {
		t.Fatalf("ListGuardrails: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("guardrails = %d, want 3", len(rows))
	}
	var testID uint
	for _, row := range rows {
		if row.Enabled || row.Kind != "keyword" {
			t.Errorf("%s enabled=%v kind=%q", row.Name, row.Enabled, row.Kind)
		}
		if row.Name == "tpl-credentials-api-keys" {
			testID = row.ID
		}
	}
	if testID == 0 {
		t.Fatal("credentials-api-keys not created")
	}

	// instantiate 传的是真实引擎：Reload 后 /test 能立刻看到新配置。
	status, raw = doRequest(t, srv, http.MethodPost,
		fmt.Sprintf("/admin/guardrails/%d/test", testID), token,
		map[string]any{"texts": []string{"AKIAIOSFODNN7EXAMPLE"}})
	assertStatus(t, status, http.StatusOK, raw)
	testResp := mustDecode[guardrailTestResp](t, raw)
	if len(testResp.Results) != 1 || testResp.Results[0].GuardrailName != "tpl-credentials-api-keys" ||
		testResp.Results[0].Action == "allow" {
		t.Errorf("test result = %+v", testResp)
	}

	// 未知模板与参数校验的状态码映射。
	status, raw = doRequest(t, srv, http.MethodPost,
		"/admin/guardrails/templates/not-a-template/instantiate", token, map[string]any{})
	assertStatus(t, status, http.StatusNotFound, raw)
	status, raw = doRequest(t, srv, http.MethodPost,
		"/admin/guardrails/templates/competitor-mention-detection/instantiate", token, map[string]any{})
	assertStatus(t, status, http.StatusBadRequest, raw)
}

// TestGuardrailTemplateEnrichmentFailureIs502 证明 llm_enrichment 失败映射为 502 且整体回滚。
func TestGuardrailTemplateEnrichmentFailureIs502(t *testing.T) {
	provider.SetAllowPrivateUpstreams(true)
	t.Cleanup(func() { provider.SetAllowPrivateUpstreams(false) })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(upstream.Close)

	srv, store, token, _ := newGuardrailServer(t)
	m := &model.AIModel{
		Provider: "test-provider", ModelID: "enrich-model", ModelName: "enrich-model",
		URL:          upstream.URL + "/v1",
		ProtocolType: protocol.TypeOpenAICompletions, BillingMode: model.BillingModePerToken, Enabled: true,
	}
	if err := store.CreateProviderModel(context.Background(), m); err != nil {
		t.Fatalf("create enrichment model: %v", err)
	}

	status, raw := doRequest(t, srv, http.MethodPost,
		"/admin/guardrails/templates/aviation-operations-security/instantiate", token,
		map[string]any{
			"parameters": map[string]string{"brand_name": "Acme Airlines"},
			"model_id":   m.ID,
		})
	assertStatus(t, status, http.StatusBadGateway, raw)
	rows, err := store.ListGuardrails(context.Background())
	if err != nil {
		t.Fatalf("ListGuardrails: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("guardrails after failed enrichment = %d, want 0", len(rows))
	}
}

// ---------------------------------------------------------------------------
// 收尾必办：kind 配置 timeout 派生、/test 限流、模板依赖失败状态码
// ---------------------------------------------------------------------------

// judgeBody 返回一份合法的最小 llm_judge 创建请求；timeout 为空时省略 config.timeout。
func judgeBody(name, timeout string) map[string]any {
	cfg := map[string]any{
		"model_id": 1,
		"criteria": []map[string]any{{"name": "policy", "description": "是否违反政策", "weight": 100}},
	}
	if timeout != "" {
		cfg["timeout"] = timeout
	}
	return map[string]any{
		"name": name, "kind": "llm_judge", "event_hooks": []string{"pre_call"}, "config": cfg,
	}
}

// TestGuardrailTimeoutDerivedFromKindConfig 覆盖设计 §6.3:1196：kind 配置里的
// timeout 优先于顶层 timeout_ms，落库的 timeout_ms 必须供引擎作父 deadline。
func TestGuardrailTimeoutDerivedFromKindConfig(t *testing.T) {
	srv, store, token, _ := newGuardrailServer(t)
	created := createGuardrail(t, srv, token, judgeBody("judge-timeout", "30s"))
	if created.TimeoutMS != 30000 {
		t.Errorf("created timeout_ms = %d, want 30000 (config.timeout=30s)", created.TimeoutMS)
	}
	row, err := store.GetGuardrail(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("read stored guardrail: %v", err)
	}
	if row.TimeoutMS != 30000 {
		t.Errorf("stored timeout_ms = %d, want 30000 (engine parent deadline must not be 5s)", row.TimeoutMS)
	}

	// 显式 timeout_ms 也不能覆盖自带 timeout 的类型。
	status, raw := doRequest(t, srv, http.MethodPut, "/admin/guardrails/"+itoa(created.ID), token,
		map[string]any{"timeout_ms": 1200})
	assertStatus(t, status, http.StatusOK, raw)
	if got := mustDecode[guardrailItem](t, raw).TimeoutMS; got != 30000 {
		t.Errorf("updated timeout_ms = %d, want 30000 (kind config wins)", got)
	}

	// 顶层 timeout_ms 的 100-60000 校验不能因派生而失效。
	for _, bad := range []int{99, 60001} {
		body := judgeBody("judge-bad-ms-"+itoa(uint(bad)), "30s")
		body["timeout_ms"] = bad
		status, raw = doRequest(t, srv, http.MethodPost, "/admin/guardrails", token, body)
		assertStatus(t, status, http.StatusBadRequest, raw)
		if !strings.Contains(decodeError(t, raw).Error.Message, "timeout_ms") {
			t.Errorf("timeout_ms=%d error = %q, want timeout_ms range error", bad,
				decodeError(t, raw).Error.Message)
		}
	}

	// config.timeout 省略时按类型默认值落库（llm_judge 缺省 10s）。
	def := createGuardrail(t, srv, token, judgeBody("judge-default-timeout", ""))
	if def.TimeoutMS != 10000 {
		t.Errorf("default timeout_ms = %d, want 10000 (llm_judge default)", def.TimeoutMS)
	}

	// 无自带 timeout 的类型仍由顶层 timeout_ms 决定。
	keyword := keywordBody("keyword-explicit-timeout")
	keyword["timeout_ms"] = 1200
	if got := createGuardrail(t, srv, token, keyword).TimeoutMS; got != 1200 {
		t.Errorf("keyword timeout_ms = %d, want 1200", got)
	}
}

// TestGuardrailTestRateLimitByAdmin 覆盖设计 §6.3:1223：测试面板按管理员维度限流，
// 拦住管理员 token 无限次触发真实上游调用；配额按用户独立。
func TestGuardrailTestRateLimitByAdmin(t *testing.T) {
	srv, store, token, _ := newGuardrailServer(t)
	created := createGuardrail(t, srv, token, keywordBody("rate-limited"))
	path := "/admin/guardrails/" + itoa(created.ID) + "/test"
	body := map[string]any{"texts": []string{"forbidden"}}
	const limit = 20

	for i := 1; i <= limit; i++ {
		status, raw := doRequest(t, srv, http.MethodPost, path, token, body)
		if status != http.StatusOK {
			t.Fatalf("第 %d 次 /test status = %d, want 200, body: %s", i, status, raw)
		}
	}
	status, raw := doRequest(t, srv, http.MethodPost, path, token, body)
	assertStatus(t, status, http.StatusTooManyRequests, raw)
	if msg := decodeError(t, raw).Error.Message; !strings.Contains(msg, "rate limit") {
		t.Errorf("429 message = %q, want rate limit hint", msg)
	}

	// 另一个管理员有独立配额，不被前一个管理员耗尽。
	_, token2 := seedUser(t, store, "root2", model.RoleAdmin, true)
	status, raw = doRequest(t, srv, http.MethodPost, path, token2, body)
	assertStatus(t, status, http.StatusOK, raw)
}

// TestGuardrailTemplateDependencyFailureIs503 钉死 Task 22 审查 Minor 修复：
// ResolveChatModel 失败同时包了 ErrInvalidParameter 与 ErrGuardrailUnavailable，
// 可用性哨兵必须先判，DB/依赖瞬时故障不能落到 400。
func TestGuardrailTemplateDependencyFailureIs503(t *testing.T) {
	srv, _, token, _ := newGuardrailServer(t)
	status, raw := doRequest(t, srv, http.MethodPost,
		"/admin/guardrails/templates/aviation-operations-security/instantiate", token,
		map[string]any{
			"parameters": map[string]string{"brand_name": "Acme Airlines"},
			"model_id":   99999, // 不存在的模型 → ResolveChatModel 报 ErrGuardrailUnavailable
		})
	assertStatus(t, status, http.StatusServiceUnavailable, raw)
}

// TestGuardrailMaskedConfigCannotBeWrittenBack 钉死「GET 详情 → 原样 PUT config」不得
// 把掩码值当成真实凭据键名落库：header_secrets.Authorization 会脱敏成 ap***ey，
// 静默落库后运行期会报 has no usable header secret，默认 fail_closed 下全站 503。
func TestGuardrailMaskedConfigCannotBeWrittenBack(t *testing.T) {
	srv, store, token, _ := newGuardrailServer(t)
	cred := createCredential(t, srv, token, "http-guard-cred",
		[]map[string]any{headerSecret("api_key", "sk-real-value")}, nil)
	created := createGuardrail(t, srv, token, map[string]any{
		"name": "masked-roundtrip", "kind": "http", "event_hooks": []string{"pre_call"},
		"config": map[string]any{
			"url": "https://guard.example.com/check", "credential_id": cred.ID,
			"header_secrets": map[string]string{"Authorization": "api_key"},
		},
	})

	status, raw := doRequest(t, srv, http.MethodGet, "/admin/guardrails/"+itoa(created.ID), token, nil)
	assertStatus(t, status, http.StatusOK, raw)
	detail := mustDecode[guardrailItem](t, raw)
	secrets, ok := detail.Config["header_secrets"].(map[string]any)
	if !ok {
		t.Fatalf("GET config missing header_secrets: %v", detail.Config)
	}
	if got := secrets["Authorization"]; got != "ap***ey" {
		t.Fatalf("GET header_secrets.Authorization = %v, want masked ap***ey", got)
	}

	// 读详情 → 改一个字段 → 原样 PUT config：必须显式 400，而不是把掩码落库。
	detail.Config["headers"] = map[string]string{"X-Tenant": "aigate"}
	status, raw = doRequest(t, srv, http.MethodPut, "/admin/guardrails/"+itoa(created.ID), token,
		map[string]any{"name": "masked-roundtrip-renamed", "config": detail.Config})
	assertStatus(t, status, http.StatusBadRequest, raw)
	if msg := decodeError(t, raw).Error.Message; !strings.Contains(msg, "masked") {
		t.Errorf("400 message = %q, want masked-secret hint", msg)
	}

	// 创建路径同样不能把掩码当真实键名落库。
	status, raw = doRequest(t, srv, http.MethodPost, "/admin/guardrails", token, map[string]any{
		"name": "masked-create", "kind": "http", "event_hooks": []string{"pre_call"},
		"config": detail.Config,
	})
	assertStatus(t, status, http.StatusBadRequest, raw)
	if msg := decodeError(t, raw).Error.Message; !strings.Contains(msg, "masked") {
		t.Errorf("POST 400 message = %q, want masked-secret hint", msg)
	}

	// 被拒绝后 DB 里的真实凭据键名与名称都不变（写前拒绝，没有部分落库）。
	row, err := store.GetGuardrail(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("read guardrail: %v", err)
	}
	if row.Name != "masked-roundtrip" {
		t.Errorf("name changed on rejected PUT: %q", row.Name)
	}
	if !strings.Contains(row.Config, `"Authorization":"api_key"`) {
		t.Errorf("stored config lost the real secret key: %s", row.Config)
	}

	// 显式重填真实键名仍可成功；省略 config 的局部更新也不受影响。
	real := map[string]any{
		"url": "https://guard.example.com/check", "credential_id": cred.ID,
		"header_secrets": map[string]string{"Authorization": "api_key"},
	}
	status, raw = doRequest(t, srv, http.MethodPut, "/admin/guardrails/"+itoa(created.ID), token,
		map[string]any{"config": real})
	assertStatus(t, status, http.StatusOK, raw)
	status, raw = doRequest(t, srv, http.MethodPut, "/admin/guardrails/"+itoa(created.ID), token,
		map[string]any{"enabled": false})
	assertStatus(t, status, http.StatusOK, raw)
	row, err = store.GetGuardrail(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("read guardrail after valid PUT: %v", err)
	}
	if !strings.Contains(row.Config, `"Authorization":"api_key"`) {
		t.Errorf("stored config lost the real secret key after valid PUT: %s", row.Config)
	}
}

// TestDeleteServiceModelReloadsGuardrailSnapshot 覆盖删除下游模型后引擎快照同步刷新：
// 该删除会级联清掉 scope=model 的护栏绑定，若不 Reload，本实例的旧快照仍会让护栏
// 命中一个已不存在的下游名（设计 §6.4 要求所有写路径同步 Reload）。
func TestDeleteServiceModelReloadsGuardrailSnapshot(t *testing.T) {
	withStrategies(t)
	srv, store, token, eng := newGuardrailServer(t)

	created := createGuardrail(t, srv, token, keywordBody("reload-on-delete"))
	svc := createServiceModelBody(t, srv, token, serviceModelBody("Reload-Svc"))
	status, raw := doRequest(t, srv, http.MethodPut, "/admin/guardrails/"+itoa(created.ID)+"/bindings", token,
		map[string]any{"bindings": []map[string]any{{"scope": "model", "target_id": svc.ID}}})
	assertStatus(t, status, http.StatusOK, raw)

	// Surface 按解码后的 JSON 形态扫描（messages 是 []any），所以每次新建一份 body。
	meta := guardrail.Meta{RequestID: "reload-1", Route: "chat.completions", ServiceModelID: svc.ID}
	surface := func() guardrail.Surface {
		return guardrail.NewChatRequestSurface(map[string]any{
			"messages": []any{map[string]any{"role": "user", "content": "forbidden"}},
		})
	}
	// 绑定存在时，该下游名的请求会命中护栏。
	decision, err := eng.Before(context.Background(), surface(), meta)
	if err != nil {
		t.Fatalf("engine before delete: %v", err)
	}
	if decision.Action != guardrail.ActionBlock {
		t.Fatalf("before delete action = %q, want block (binding must be live)", decision.Action)
	}

	status, raw = doRequest(t, srv, http.MethodDelete, "/admin/service-models/"+itoa(svc.ID), token, nil)
	if status != http.StatusNoContent {
		t.Fatalf("delete service model = %d (body=%s)", status, raw)
	}

	// Reload 后同一下游名不再命中（绑定已被级联清除）。若删除路径漏了 Reload，
	// 这里的旧快照仍会 block。
	decision, err = eng.Before(context.Background(), surface(), meta)
	if err != nil {
		t.Fatalf("engine after delete: %v", err)
	}
	if decision.Action == guardrail.ActionBlock {
		t.Fatalf("after delete action = %q, want the stale binding to be gone (reload missing)", decision.Action)
	}
	_ = store
}

// TestDeleteProviderModelReloadsGuardrailSnapshot 覆盖删除上游模型级联删掉自动下游模型后
// 引擎快照同步刷新：级联会清掉 scope=model 的护栏绑定，若不 Reload，本实例的旧快照仍会
// 让护栏命中一个已不存在的下游名（设计 §6.4 要求所有写路径同步 Reload）。
func TestDeleteProviderModelReloadsGuardrailSnapshot(t *testing.T) {
	withStrategies(t)
	srv, store, token, eng := newGuardrailServer(t)

	created := createGuardrail(t, srv, token, keywordBody("reload-after-upstream-delete"))
	status, raw := doRequest(t, srv, http.MethodPost, "/admin/provider-models", token, map[string]any{
		"provider": "mock", "model_id": "reload-up", "model_name": "reload-up",
		"url": "https://upstream.example/v1", "model_type": model.ModelTypeOpenAI,
	})
	assertStatus(t, status, http.StatusCreated, raw)
	upID := mustDecode[modelResp](t, raw).ID
	svc, err := store.GetServiceModelByNameKey(context.Background(),
		model.NormalizeServiceModelName("mock/reload-up"))
	if err != nil {
		t.Fatalf("auto service model not created: %v", err)
	}
	status, raw = doRequest(t, srv, http.MethodPut, "/admin/guardrails/"+itoa(created.ID)+"/bindings", token,
		map[string]any{"bindings": []map[string]any{{"scope": "model", "target_id": svc.ID}}})
	assertStatus(t, status, http.StatusOK, raw)

	meta := guardrail.Meta{RequestID: "reload-up-1", Route: "chat.completions", ServiceModelID: svc.ID}
	surface := func() guardrail.Surface {
		return guardrail.NewChatRequestSurface(map[string]any{
			"messages": []any{map[string]any{"role": "user", "content": "forbidden"}},
		})
	}
	decision, err := eng.Before(context.Background(), surface(), meta)
	if err != nil {
		t.Fatalf("engine before delete: %v", err)
	}
	if decision.Action != guardrail.ActionBlock {
		t.Fatalf("before delete action = %q, want block (binding must be live)", decision.Action)
	}

	status, raw = doRequest(t, srv, http.MethodDelete, "/admin/provider-models/"+itoa(upID), token, nil)
	assertStatus(t, status, http.StatusOK, raw)

	decision, err = eng.Before(context.Background(), surface(), meta)
	if err != nil {
		t.Fatalf("engine after delete: %v", err)
	}
	if decision.Action == guardrail.ActionBlock {
		t.Fatalf("after delete action = %q, want the stale binding to be gone (reload missing)", decision.Action)
	}
}
