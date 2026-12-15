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

package proxy_test

// 本文件是护栏接入 chat 数据面的黑盒用例（设计 §5.1、§5.6、§5.7）：
// 经真实 HTTP 往返驱动 /v1/chat/completions，断言状态码、错误体、上游实际收到的
// body 与用量落库行为。
//
// 夹具复用 testing_test.go 的 store / 上游 / 密钥构造与 anthropic_ingress_test.go 的
// 用量等待辅助；额外装配点只有「带引擎的 Handler」，因此这里自带一个 env 构造
// （newGuardrailEnv），而不改动共享的 newEnv。
//
// 护栏行必须显式写 FailureMode=fail_closed（引擎把空串判为无效配置，命中即 503），
// 该约束由 guardrail_sink_internal_test.go 的 proxy.CreateKeywordGuardrailForTest 统一兜住。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aigate/internal/billing"
	"aigate/internal/guardrail"
	"aigate/internal/model"
	"aigate/internal/proxy"
)

// okChatBodyHello 是 content 为 "hello" 的成功响应（post_call 用例要扫这段文本）。
const okChatBodyHello = `{"id":"chatcmpl-h","object":"chat.completion","model":"mock-a",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`

// newGuardrailEnv 组装一套带护栏引擎的数据面夹具。
//
// 与 newEnv 的唯一差异是多装了引擎；其余组件（隔离 store、mock 上游、用量写入器、
// auto 价目来源）与生产装配一致，用量写入器在用例结束排空。
func newGuardrailEnv(
	t *testing.T,
	respond func(w http.ResponseWriter, r *http.Request),
) (*env, *guardrail.Engine) {
	t.Helper()
	allowPrivateUpstreams(t)

	store, dsn := newTestStore(t)
	upstream, rec := startUpstream(t, respond)

	usage := proxy.NewUsageWriter(store, 0, nil)
	usage.Start()

	eng := proxy.StartGuardrailEngineForTest(t, store)

	mux := http.NewServeMux()
	handler := proxy.NewHandler(store, usage, 429)
	handler.SetAutoPriceSource(billing.NewStoreSource(store))
	handler.SetGuardrailEngine(eng)
	handler.Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	e := &env{
		store:    store,
		dsn:      dsn,
		usage:    usage,
		user:     mustCreateUser(t, store, "guardrail-tester"),
		upstream: upstream,
		rec:      rec,
		server:   server,
		client:   server.Client(),
	}
	t.Cleanup(e.stopUsage)
	return e, eng
}

// bindMockModel 入库一个指向 mock 上游的模型并绑定到一枚新密钥。
func bindMockModel(t *testing.T, e *env, modelID string) (*model.AIModel, *model.APIKey, string) {
	t.Helper()
	m := mustCreateAIModel(t, e.store, newAIModel(modelID, e.upstream.URL))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
	return m, key, token
}

// guardrailErrorPayload 是护栏错误体的解析目标。
//
// httpx.ErrorDetail 的护栏补充字段由 Task 13 添加，本 Task 在 httpx 之外写出同样的
// JSON 形状，因此这里用本地结构解析，不依赖尚未落地的字段。
type guardrailErrorPayload struct {
	Error struct {
		Message       string   `json:"message"`
		Type          string   `json:"type"`
		Code          int      `json:"code"`
		GuardrailName string   `json:"guardrail_name"`
		GuardrailKind string   `json:"guardrail_kind"`
		Stage         string   `json:"stage"`
		Categories    []string `json:"categories"`
	} `json:"error"`
}

// decodeGuardrailError 解析护栏错误体并返回补充字段。
func decodeGuardrailError(t *testing.T, resp *http.Response) guardrailErrorPayload {
	t.Helper()
	body := readBody(t, resp)
	var payload guardrailErrorPayload
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("decode guardrail error body %q: %v", body, err)
	}
	return payload
}

// chatMessagesContain 从上游收到的 body 里取第一条 user 消息的 content 文本。
func chatMessagesContain(t *testing.T, body map[string]any) string {
	t.Helper()
	messages, ok := body["messages"].([]any)
	if !ok {
		return ""
	}
	var texts []string
	for _, raw := range messages {
		msg, _ := raw.(map[string]any)
		if s, ok := msg["content"].(string); ok {
			texts = append(texts, s)
		}
	}
	return strings.Join(texts, "\n")
}

// ---------------------------------------------------------------------------
// 1. pre_call block：400 + 上游 0 次调用 + 用量 0 行
// ---------------------------------------------------------------------------

func TestChatPreCallBlockNoUsage(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name:     "pre-block",
		Hooks:    `["pre_call"]`,
		Config:   `{"words":[{"value":"forbidden","action":"block"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"this is forbidden content"}]}`, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", resp.StatusCode, readBody(t, resp))
	}
	detail := decodeGuardrailError(t, resp)
	if detail.Error.Type != "guardrail_violation" {
		t.Fatalf("error.type = %q, want guardrail_violation", detail.Error.Type)
	}
	if detail.Error.Code != http.StatusBadRequest {
		t.Fatalf("error.code = %d, want 400", detail.Error.Code)
	}
	if detail.Error.GuardrailName != "pre-block" {
		t.Fatalf("error.guardrail_name = %q, want pre-block", detail.Error.GuardrailName)
	}

	if calls := e.rec.Calls(); calls != 0 {
		t.Fatalf("上游调用次数 = %d, want 0（pre_call 拦截不应发起上游请求）", calls)
	}
	e.stopUsage()
	read := openReadDB(t, e.dsn)
	if n := countRows(t, read, &model.LLMUsageLog{}); n != 0 {
		t.Fatalf("用量行数 = %d, want 0（被 pre_call 拦截的请求不记用量）", n)
	}
}

// ---------------------------------------------------------------------------
// 2. pre_call mask：上游收到的 body 里是 mask_tag
// ---------------------------------------------------------------------------

func TestChatPreCallMaskUpstreamSeesMasked(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name:     "pre-mask",
		Hooks:    `["pre_call"]`,
		Config:   `{"mask_tag":"[MASKED]","words":[{"value":"topsecretvalue","action":"mask"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"key is topsecretvalue ok"}]}`, nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)

	upstreamBody := e.rec.Body()
	if upstreamBody == nil {
		t.Fatal("上游未收到可解析的 JSON body")
	}
	text := chatMessagesContain(t, upstreamBody)
	if strings.Contains(text, "topsecretvalue") {
		t.Fatalf("上游收到的 content = %q, want 不含原文", text)
	}
	if !strings.Contains(text, "[MASKED]") {
		t.Fatalf("上游收到的 content = %q, want 含 mask_tag", text)
	}

	// 客户端收到的响应是上游的原文（post_call 没有护栏，响应不被改写）。
	got := readBody(t, resp)
	if !strings.Contains(got, "hello") {
		t.Fatalf("响应体 = %q, want 上游原样内容", got)
	}
}

// ---------------------------------------------------------------------------
// 3. post_call block：400，但用量表 1 行且状态码 400
// ---------------------------------------------------------------------------

func TestChatPostCallBlockStillLogsUsage(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name:     "post-block",
		Hooks:    `["post_call"]`,
		Config:   `{"words":[{"value":"hello","action":"block"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	key, _, token := bindMockModel(t, e, "mock-a")
	_ = key

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", resp.StatusCode, readBody(t, resp))
	}
	detail := decodeGuardrailError(t, resp)
	if detail.Error.Type != "guardrail_violation" {
		t.Fatalf("error.type = %q, want guardrail_violation", detail.Error.Type)
	}
	if calls := e.rec.Calls(); calls != 1 {
		t.Fatalf("上游调用次数 = %d, want 1", calls)
	}

	e.stopUsage()
	read := openReadDB(t, e.dsn)
	if n := countRows(t, read, &model.LLMUsageLog{}); n != 1 {
		t.Fatalf("用量行数 = %d, want 1（上游已返回，token 已消耗）", n)
	}
	row := latestUsageLog(t, read)
	if row.StatusCode != http.StatusBadRequest {
		t.Fatalf("用量行 status_code = %d, want 400", row.StatusCode)
	}
	if row.TotalTokens != 5 {
		t.Fatalf("用量行 total_tokens = %d, want 5", row.TotalTokens)
	}
}

// ---------------------------------------------------------------------------
// 4. metadata.guardrails 点名并被剥离
// ---------------------------------------------------------------------------

func TestChatMetadataStrippedBeforeUpstream(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name:   "g1",
		Hooks:  `["pre_call"]`,
		Config: `{"words":[{"value":"never-matches-token","action":"block"}]}`,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"hi"}],`+
			`"metadata":{"guardrails":["g1"],"trace":"keep-me"}}`, nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)

	// 点名护栏必须真的被执行过：X-AIGate-Guardrails 由执行结果拼出。
	if got := resp.Header.Get("X-AIGate-Guardrails"); got != "g1" {
		t.Fatalf("X-AIGate-Guardrails = %q, want g1", got)
	}

	upstreamBody := e.rec.Body()
	if upstreamBody == nil {
		t.Fatal("上游未收到可解析的 JSON body")
	}
	metadata, ok := upstreamBody["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("上游 body 的 metadata = %#v, want 保留非控制键的对象", upstreamBody["metadata"])
	}
	if _, exists := metadata["guardrails"]; exists {
		t.Fatal("metadata.guardrails 必须从转发 body 剥离")
	}
	if metadata["trace"] != "keep-me" {
		t.Fatalf("metadata.trace = %#v, want keep-me（只删控制键）", metadata["trace"])
	}
}

// ---------------------------------------------------------------------------
// 5. 点名未知护栏：400 unknown_guardrail，上游 0 次
// ---------------------------------------------------------------------------

func TestChatUnknownGuardrailRejected(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"hi"}],`+
			`"metadata":{"guardrails":["nope"]}}`, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", resp.StatusCode, readBody(t, resp))
	}
	detail := decodeGuardrailError(t, resp)
	if detail.Error.Type != "unknown_guardrail" {
		t.Fatalf("error.type = %q, want unknown_guardrail", detail.Error.Type)
	}
	if calls := e.rec.Calls(); calls != 0 {
		t.Fatalf("上游调用次数 = %d, want 0", calls)
	}
}

// ---------------------------------------------------------------------------
// 6. mask 后 body 重建失败：500，上游 0 次调用
// ---------------------------------------------------------------------------

func TestChatMaskMarshalFailureRejected(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name:     "pre-mask",
		Hooks:    `["pre_call"]`,
		Config:   `{"mask_tag":"[MASKED]","words":[{"value":"topsecretvalue","action":"mask"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	// 该分支只能白盒注入：reqBody 来自 JSON 解析，map 里不可能出现不可序列化值，
	// 因此用同包测试钩子模拟 rewriteBodyForTarget 返回 nil。
	restore := proxy.InstallChatBodyRebuildFailureForTest()
	defer restore()

	resp := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"key is topsecretvalue"}]}`, nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%s)", resp.StatusCode, readBody(t, resp))
	}
	if calls := e.rec.Calls(); calls != 0 {
		t.Fatalf("上游调用次数 = %d, want 0（绝不能把 nil body 转发给上游）", calls)
	}
}

// ---------------------------------------------------------------------------
// 7. 兼容性：引擎为 nil 时行为完全不变
// ---------------------------------------------------------------------------

func TestChatNilEngineBehaviorUnchanged(t *testing.T) {
	// newEnv 不装配引擎，等价于未启用护栏的部署。
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	if body := readBody(t, resp); !strings.Contains(body, "hello") {
		t.Fatalf("响应体 = %q, want 上游原样内容", body)
	}
	if got := resp.Header.Get("X-AIGate-Guardrails"); got != "" {
		t.Fatalf("未启用护栏时不应写 X-AIGate-Guardrails, got %q", got)
	}
	if got := resp.Header.Get("X-AIGate-Guardrail-Outcome"); got != "" {
		t.Fatalf("未启用护栏时不应写 X-AIGate-Guardrail-Outcome, got %q", got)
	}
	if got := resp.Header.Get("X-AIGate-Request-Id"); got != "" {
		t.Fatalf("未启用护栏时不应生成请求 ID, got %q", got)
	}
}

// ---------------------------------------------------------------------------
// 8. 关闭键不生效（metadata.guardrails 只点名启用，没有关闭语义）
// ---------------------------------------------------------------------------

func TestChatOptOutKeysIgnored(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name:     "site-block",
		Hooks:    `["pre_call"]`,
		Config:   `{"words":[{"value":"forbidden","action":"block"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"forbidden"}],`+
			`"metadata":{"disable_global_guardrails":true},"disable_global_guardrails":true,`+
			`"guardrails_opt_out":true}`, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（请求方不得用关闭键削弱站点策略）", resp.StatusCode)
	}
	detail := decodeGuardrailError(t, resp)
	if detail.Error.Type != "guardrail_violation" {
		t.Fatalf("error.type = %q, want guardrail_violation", detail.Error.Type)
	}
}
