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
// （newGuardrailEnv）。newEnv / newGuardrailEnv 都支持可选 middleware 做请求 ID 关联断言。
//
// 护栏行必须显式写 FailureMode=fail_closed（引擎把空串判为无效配置，命中即 503），
// 该约束由 guardrail_sink_internal_test.go 的 proxy.CreateKeywordGuardrailForTest 统一兜住。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"aigate/internal/billing"
	"aigate/internal/event"
	"aigate/internal/guardrail"
	"aigate/internal/model"
	"aigate/internal/proxy"
	"aigate/internal/requestlog"
)

// okChatBodyHello 是 content 为 "hello" 的成功响应（post_call 用例要扫这段文本）。
const okChatBodyHello = `{"id":"chatcmpl-h","object":"chat.completion","model":"mock-a",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`

// newGuardrailEnv 组装一套带护栏引擎的数据面夹具。
//
// 与 newEnv 的唯一差异是多装了引擎；其余组件（隔离 store、mock 上游、用量写入器、
// auto 价目来源）与生产装配一致，用量写入器在用例结束排空。
// middleware 可选：与 newEnv 同口径，用于装配 requestlog.Middleware 做请求 ID 关联断言。
func newGuardrailEnv(
	t *testing.T,
	respond func(w http.ResponseWriter, r *http.Request),
	middleware ...func(http.Handler) http.Handler,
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
	var gateway http.Handler = mux
	for i := len(middleware) - 1; i >= 0; i-- {
		gateway = middleware[i](gateway)
	}
	server := httptest.NewServer(gateway)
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
func bindMockModel(t *testing.T, e *env, modelID string) (*model.ProviderModel, *model.APIKey, string) {
	t.Helper()
	m := mustCreateProviderModel(t, e.store, newProviderModel(modelID, e.upstream.URL))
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
	if detail.Error.GuardrailKind != "keyword" {
		t.Fatalf("error.guardrail_kind = %q, want keyword", detail.Error.GuardrailKind)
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

	// 带 metadata.guardrails：让「剥离控制键后重建 body」这一步也走到同一个判空分支，
	// 否则本用例只覆盖 mask 回写后的重建，剥离路径的判空无人钉住。
	resp := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"key is topsecretvalue"}],`+
			`"metadata":{"guardrails":["pre-mask"]}}`, nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%s)", resp.StatusCode, readBody(t, resp))
	}
	if calls := e.rec.Calls(); calls != 0 {
		t.Fatalf("上游调用次数 = %d, want 0（绝不能把 nil body 转发给上游）", calls)
	}
}

// TestChatStripMetadataRebuildFailureRejected：只剥离 metadata.guardrails（不触发 mask）
// 时，重建失败的判空分支同样必须拒绝转发。与上一条用例分工：那条走 mask 回写路径，
// 这条专门走「剥离后重建」路径。
func TestChatStripMetadataRebuildFailureRejected(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name:   "noop-g",
		Hooks:  `["pre_call"]`,
		Config: `{"words":[{"value":"never-matches-token","action":"block"}]}`,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	restore := proxy.InstallChatBodyRebuildFailureForTest()
	defer restore()

	resp := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"hi"}],`+
			`"metadata":{"guardrails":["noop-g"]}}`, nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%s)", resp.StatusCode, readBody(t, resp))
	}
	if calls := e.rec.Calls(); calls != 0 {
		t.Fatalf("上游调用次数 = %d, want 0（剥离后重建失败不得转发）", calls)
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

// ---------------------------------------------------------------------------
// 9. 响应头（设计 §5.6）
// ---------------------------------------------------------------------------

// respondSSEHello 是最小 SSE mock 上游。
func respondSSEHello(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, chunk := range []string{`data: {"choices":[{"delta":{"content":"he"}}]}` + "\n\n", "data: [DONE]\n\n"} {
		_, _ = io.WriteString(w, chunk)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
}

// assertOutcome 断言 X-AIGate-Guardrail-Outcome 取值只能是 Action 的五个字面值。
func assertOutcome(t *testing.T, resp *http.Response, want string) {
	t.Helper()
	got := resp.Header.Get("X-AIGate-Guardrail-Outcome")
	if got != want {
		t.Fatalf("X-AIGate-Guardrail-Outcome = %q, want %q", got, want)
	}
	if want == "" {
		return
	}
	for _, allowed := range []string{"allow", "flag", "mask", "block", "error"} {
		if got == allowed {
			return
		}
	}
	t.Fatalf("X-AIGate-Guardrail-Outcome = %q, 不在 Action 的五个字面值内", got)
}

// TestGuardrailHeaders：护栏名按 ID 升序、逗号分隔；非流式写 Outcome；
// 流式 observe 只写 Guardrails、不写 Outcome（Task 20 硬约束）。
func TestGuardrailHeaders(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	// 故意让名字的字典序与 ID 升序相反，钉住「按 ID 排序」而非按名字或执行顺序。
	firstID := proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "z-first", Hooks: `["pre_call"]`,
		Config: `{"words":[{"value":"hi","action":"log"}]}`, BindSite: true,
	})
	secondID := proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "a-second", Hooks: `["pre_call"]`,
		Config: `{"words":[{"value":"hi","action":"log"}]}`, BindSite: true,
	})
	if firstID >= secondID {
		t.Fatalf("夹具应保证 ID 升序: first=%d second=%d", firstID, secondID)
	}
	// post_call 命中响应文本，最终裁决为 flag：验证 Outcome 由结论确定时写出。
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "post-flag", Hooks: `["post_call"]`,
		Config: `{"words":[{"value":"hello","action":"log"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	// 非流式：结论确定，两个头都写。
	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Guardrails"); got != "z-first,a-second" {
		t.Fatalf("X-AIGate-Guardrails = %q, want z-first,a-second（ID 升序）", got)
	}
	assertOutcome(t, resp, "flag")
}

// TestGuardrailStreamingOmitsOutcome：流式 observe 下结论未定，只写 Guardrails 不写 Outcome
// （判据是 stream_mode/入口是否为 buffer，不是 Observe 返回的 Decision；Task 20 硬约束）。
func TestGuardrailStreamingOmitsOutcome(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondSSEHello)
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "stream-flag", Hooks: `["pre_call"]`,
		Config: `{"words":[{"value":"hi","action":"log"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token,
		`{"model":"mock-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Guardrails"); got != "stream-flag" {
		t.Fatalf("流式 X-AIGate-Guardrails = %q, want stream-flag", got)
	}
	assertOutcome(t, resp, "")
	if body := readBody(t, resp); !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("流式响应体 = %q, want SSE 内容", body)
	}
}

// requestIDCollector 记录请求日志中间件投递的日志行 ID。
type requestIDCollector struct {
	mu sync.Mutex
	id string
}

func (c *requestIDCollector) Submit(e requestlog.Entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.id = e.ID
}

func (c *requestIDCollector) ID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.id
}

var hex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

// TestRequestIDNotOverwritten：装配请求日志中间件时，护栏复用而不覆盖日志行的 ID；
// 未装配中间件时由护栏自己生成 32 位 hex。
func TestRequestIDNotOverwritten(t *testing.T) {
	collector := &requestIDCollector{}
	mw := func(next http.Handler) http.Handler { return requestlog.Middleware(next, collector) }

	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello), mw)
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "allow-all", Hooks: `["pre_call"]`,
		Config: `{"words":[{"value":"never-matches","action":"log"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	got := resp.Header.Get("X-AIGate-Request-Id")
	if !hex32.MatchString(got) {
		t.Fatalf("X-AIGate-Request-Id = %q, want 32 位 hex", got)
	}
	if logID := collector.ID(); logID != got {
		t.Fatalf("响应头 ID = %q，日志行 id = %q，护栏不得覆盖中间件的值", got, logID)
	}

	// 未装配中间件：护栏自己生成，不依赖请求日志。
	e2, eng2 := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	proxy.CreateKeywordGuardrailForTest(t, e2.store, proxy.KeywordGuardrailSpec{
		Name: "allow-all", Hooks: `["pre_call"]`,
		Config: `{"words":[{"value":"never-matches","action":"log"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng2)
	_, _, token2 := bindMockModel(t, e2, "mock-a")
	resp2 := e2.postChat(t, token2, reqWithModel("mock-a"), nil)
	defer resp2.Body.Close()
	assertStatus(t, resp2, http.StatusOK)
	if got2 := resp2.Header.Get("X-AIGate-Request-Id"); !hex32.MatchString(got2) {
		t.Fatalf("无中间件时 X-AIGate-Request-Id = %q, want 32 位 hex", got2)
	}

	// newEnv 的可选 middleware 同样生效（无引擎时头仍来自中间件）。
	e3 := newEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello), mw)
	_, _, token3 := bindMockModel(t, e3, "mock-a")
	resp3 := e3.postChat(t, token3, reqWithModel("mock-a"), nil)
	defer resp3.Body.Close()
	assertStatus(t, resp3, http.StatusOK)
	if got3 := resp3.Header.Get("X-AIGate-Request-Id"); got3 != collector.ID() {
		t.Fatalf("newEnv 中间件 ID = %q, want %q", got3, collector.ID())
	}
}

// ---------------------------------------------------------------------------
// 10. webhook 事件（设计 §可观测性与事件）
// ---------------------------------------------------------------------------

// capturedGuardrailEvent 是接收端收到的一次投递信封。
type capturedGuardrailEvent struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// guardrailEventCapture 收集投递到 mock 接收端的事件。
type guardrailEventCapture struct {
	mu     sync.Mutex
	events []capturedGuardrailEvent
}

func (c *guardrailEventCapture) snapshot() []capturedGuardrailEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]capturedGuardrailEvent(nil), c.events...)
}

// waitEvent 轮询等待指定类型的事件投递，返回其 data。
func (c *guardrailEventCapture) waitEvent(t *testing.T, typ string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, evt := range c.snapshot() {
			if evt.Type == typ {
				return evt.Data
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("未收到 %s 事件，收到: %+v", typ, c.snapshot())
	return nil
}

// installEventCapture 装配进程内默认投递器与订阅给定事件类型的 mock 接收端。
func installEventCapture(t *testing.T, e *env, eventTypes string) (*guardrailEventCapture, *httptest.Server) {
	t.Helper()
	capture := &guardrailEventCapture{}
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var evt capturedGuardrailEvent
		if err := json.Unmarshal(body, &evt); err == nil {
			capture.mu.Lock()
			capture.events = append(capture.events, evt)
			capture.mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(receiver.Close)
	if err := e.store.CreateWebhook(ctx(), &model.Webhook{
		Name: "test-hook", URL: receiver.URL, Secret: "s", Enabled: true,
		EventTypes: eventTypes,
	}); err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	d := event.NewDispatcher(e.store, 16)
	d.Start()
	event.SetDefault(d)
	t.Cleanup(func() {
		event.SetDefault(nil)
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		d.Stop(stopCtx)
	})
	return capture, receiver
}

// installGuardrailEventCapture 装配进程内默认投递器与订阅三个护栏事件的 mock 接收端。
func installGuardrailEventCapture(t *testing.T, e *env) *guardrailEventCapture {
	t.Helper()
	capture, _ := installEventCapture(t, e,
		`["guardrail.blocked","guardrail.flagged","guardrail.error"]`)
	return capture
}

// assertGuardrailEventFields 断言事件 data 的字段集合（设计 §可观测性与事件：无原文）。
func assertGuardrailEventFields(t *testing.T, data map[string]any, wantRequestID string) {
	t.Helper()
	for _, key := range []string{"request_id", "guardrail", "kind", "stage", "model", "categories"} {
		if _, exists := data[key]; !exists {
			t.Fatalf("事件 data 缺少 %q: %v", key, data)
		}
	}
	if data["request_id"] != wantRequestID {
		t.Fatalf("data.request_id = %v, want %q（与响应头同一个值）", data["request_id"], wantRequestID)
	}
	if data["model"] != "mock-a" {
		t.Fatalf("data.model = %v, want mock-a", data["model"])
	}
	if _, ok := data["categories"].([]any); !ok {
		t.Fatalf("data.categories = %#v, want 数组", data["categories"])
	}
}

// TestGuardrailWebhookEvents：flag / block / error 三类事件都投递，载荷按设计。
func TestGuardrailWebhookEvents(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	capture := installGuardrailEventCapture(t, e)
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "flag-g", Hooks: `["pre_call"]`,
		Config: `{"words":[{"value":"hi","action":"log"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	// guardrail.flagged：命中但只记录。
	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	id := resp.Header.Get("X-AIGate-Request-Id")
	data := capture.waitEvent(t, "guardrail.flagged")
	assertGuardrailEventFields(t, data, id)
	if data["guardrail"] != "flag-g" || data["kind"] != "keyword" || data["stage"] != "pre_call" {
		t.Fatalf("guardrail.flagged data = %v", data)
	}

	// guardrail.blocked：pre_call 拒绝。
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "block-g", Hooks: `["pre_call"]`,
		Config: `{"words":[{"value":"forbidden","action":"block"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	blocked := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"forbidden"}]}`, nil)
	defer blocked.Body.Close()
	if blocked.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", blocked.StatusCode, readBody(t, blocked))
	}
	blockData := capture.waitEvent(t, "guardrail.blocked")
	assertGuardrailEventFields(t, blockData, blocked.Header.Get("X-AIGate-Request-Id"))
	if blockData["guardrail"] != "block-g" || blockData["stage"] != "pre_call" {
		t.Fatalf("guardrail.blocked data = %v", blockData)
	}

	// guardrail.error：真实的护栏失败（Evaluate 返回 error），带 error_type。
	// 点名未知护栏是调用方错误、不是护栏失败，不该进失败率监控，见下一条用例。
	proxy.CreateFailingGuardrailForTest(t, e.store, "event-failing-g", `["pre_call"]`)
	proxy.ReloadGuardrailEngineForTest(t, eng)
	failed := e.postChat(t, token, reqWithModel("mock-a"), nil)
	defer failed.Body.Close()
	if failed.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body=%s)", failed.StatusCode, readBody(t, failed))
	}
	errData := capture.waitEvent(t, "guardrail.error")
	assertGuardrailEventFields(t, errData, failed.Header.Get("X-AIGate-Request-Id"))
	if errData["error_type"] != "internal_error" {
		t.Fatalf("guardrail.error data.error_type = %v, want internal_error（复用 guardrailErrorType 口径）", errData["error_type"])
	}
	if errData["guardrail"] != "event-failing-g" || errData["stage"] != "pre_call" {
		t.Fatalf("guardrail.error data = %v", errData)
	}
}

// TestGuardrailWebhookEventEchoesDownstreamName：webhook 事件的 data.model 按回显口径
// 报下游名 service_models.name，而不是上游 model_id（设计 §7 / 裁决 38）。
func TestGuardrailWebhookEventEchoesDownstreamName(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	capture := installGuardrailEventCapture(t, e)
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "echo-g", Hooks: `["pre_call"]`,
		Config: `{"words":[{"value":"hi","action":"log"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	m := mustCreateProviderModel(t, e.store, newProviderModel("up-guard", e.upstream.URL))
	svc := mustCreateServiceModel(t, e.store, "Public-Guard")
	mustAddTarget(t, e.store, svc.ID, m.ID, 0)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	resp := e.postChat(t, token, reqWithModel("Public-Guard"), nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	data := capture.waitEvent(t, "guardrail.flagged")
	if data["model"] != "Public-Guard" {
		t.Fatalf("guardrail.flagged data.model = %v, want downstream name Public-Guard", data["model"])
	}
}

// TestChatPreCallActionErrorSingleErrorEvent：同一次 pre_call 的聚合 ActionError
// 恰好发一条 guardrail.error（决策事件与 fail_closed 补发点不得双发）。
func TestChatPreCallActionErrorSingleErrorEvent(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	capture := installGuardrailEventCapture(t, e)
	proxy.CreateFailingGuardrailForTest(t, e.store, "single-error-event-g", `["pre_call"]`)
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body=%s)", resp.StatusCode, readBody(t, resp))
	}
	requestID := resp.Header.Get("X-AIGate-Request-Id")
	data := capture.waitEvent(t, "guardrail.error")
	assertGuardrailEventFields(t, data, requestID)
	if data["error_type"] != "internal_error" || data["stage"] != "pre_call" ||
		data["guardrail"] != "single-error-event-g" {
		t.Fatalf("guardrail.error data = %v", data)
	}
	time.Sleep(200 * time.Millisecond) // 给可能的第二次投递留出窗口
	n := 0
	for _, evt := range capture.snapshot() {
		if evt.Type == "guardrail.error" && evt.Data["request_id"] == requestID {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("同一次 pre_call ActionError 投递 guardrail.error %d 次, want 1: %+v",
			n, capture.snapshot())
	}
}

// TestUnknownGuardrailDoesNotEmitErrorEvent：unknown_guardrail 是调用方点名错误，
// 不是护栏失败，不该给护栏失败率监控制造误报（§可观测性与事件）。
func TestUnknownGuardrailDoesNotEmitErrorEvent(t *testing.T) {
	e, _ := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	capture := installGuardrailEventCapture(t, e)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"hi"}],`+
			`"metadata":{"guardrails":["nope"]}}`, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", resp.StatusCode, readBody(t, resp))
	}
	if got := readBody(t, resp); !strings.Contains(got, "unknown_guardrail") {
		t.Fatalf("错误体 = %s, want unknown_guardrail", got)
	}
	time.Sleep(200 * time.Millisecond) // 给异步投递留出窗口
	for _, evt := range capture.snapshot() {
		if evt.Type == "guardrail.error" {
			t.Fatalf("调用方点名错误不应发 guardrail.error，实得 %+v", evt)
		}
	}
}

// ---------------------------------------------------------------------------
// 10. pre_call 的 fail_closed 必须阻断（§5.6：503 guardrail_unavailable）
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// 9b. 响应侧事件的完整载荷与去重（Task 13 审查 Important 的闭环）
// ---------------------------------------------------------------------------

// TestGuardrailPostCallFlaggedEvent：post_call 的 flag 也必须发 guardrail.flagged
// （此前只在 runChatPreCall 有发射点，Commit 的 dec 走 release 无投递）。
func TestGuardrailPostCallFlaggedEvent(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	capture := installGuardrailEventCapture(t, e)
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "post-flag-g", Hooks: `["post_call"]`,
		Config: `{"words":[{"value":"hello","action":"log"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	data := capture.waitEvent(t, "guardrail.flagged")
	assertGuardrailEventFields(t, data, resp.Header.Get("X-AIGate-Request-Id"))
	if data["guardrail"] != "post-flag-g" || data["kind"] != "keyword" || data["stage"] != "post_call" {
		t.Fatalf("guardrail.flagged data = %v", data)
	}
}

// TestGuardrailPostCallBlockedEventSingleEmission：post_call block 只发一次
// guardrail.blocked，且载荷含 model/kind/stage/categories（不再从错误体反推）。
func TestGuardrailPostCallBlockedEventSingleEmission(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	capture := installGuardrailEventCapture(t, e)
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "post-block-g", Hooks: `["post_call"]`,
		Config: `{"words":[{"value":"hello","action":"block"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusBadRequest)
	data := capture.waitEvent(t, "guardrail.blocked")
	assertGuardrailEventFields(t, data, resp.Header.Get("X-AIGate-Request-Id"))
	if data["guardrail"] != "post-block-g" || data["kind"] != "keyword" || data["stage"] != "post_call" {
		t.Fatalf("guardrail.blocked data = %v", data)
	}
	time.Sleep(150 * time.Millisecond) // 给可能的第二次投递留出窗口
	n := 0
	for _, evt := range capture.snapshot() {
		if evt.Type == "guardrail.blocked" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("guardrail.blocked 投递 %d 次, want 1（删掉响应侧补发点后不得双发）", n)
	}
}

// TestGuardrailPostCallErrorEvent：After 的运行期失败经 Result 走
// emitGuardrailDecisionEvents，error_type 由 Reason 按 guardrailErrorType 分类，
// model/stage 齐全，且不与错误写回双发。
func TestGuardrailPostCallErrorEvent(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	capture := installGuardrailEventCapture(t, e)
	proxy.CreateFailingGuardrailForTest(t, e.store, "post-failing-g", `["post_call"]`)
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	data := capture.waitEvent(t, "guardrail.error")
	assertGuardrailEventFields(t, data, resp.Header.Get("X-AIGate-Request-Id"))
	if data["guardrail"] != "post-failing-g" || data["kind"] != proxy.FailingKindName ||
		data["stage"] != "post_call" || data["error_type"] != "internal_error" {
		t.Fatalf("guardrail.error data = %v", data)
	}
}

// TestGuardrailStreamingObserveFlaggedEvent：流式 Observe 的 flag 结果在流结束后
// 同样投递；且不写 Outcome 头（判据是入口是否 buffer）。
func TestGuardrailStreamingObserveFlaggedEvent(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondSSEHello)
	capture := installGuardrailEventCapture(t, e)
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "stream-post-flag", Hooks: `["post_call"]`,
		Config: `{"words":[{"value":"he","action":"log"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token,
		`{"model":"mock-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	if body := readBody(t, resp); !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("流式响应体 = %q, want SSE 内容", body)
	}
	assertOutcome(t, resp, "")
	data := capture.waitEvent(t, "guardrail.flagged")
	assertGuardrailEventFields(t, data, resp.Header.Get("X-AIGate-Request-Id"))
	if data["guardrail"] != "stream-post-flag" || data["kind"] != "keyword" ||
		data["stage"] != "post_call" {
		t.Fatalf("流式 guardrail.flagged data = %v", data)
	}
}

// TestChatPreCallFailClosedRejects：护栏运行期失败 + failure_mode=fail_closed 时，
// 引擎聚合出 ActionError。pre_call 必须回 503 且不发起上游调用——这条路径若被
// 当作 allow 放行，fail_closed 就退化成 fail_open，未脱敏内容会直送上游。
func TestChatPreCallFailClosedRejects(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	proxy.CreateFailingGuardrailForTest(t, e.store, "pre-failing", `["pre_call"]`)
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"must not reach upstream"}]}`, nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503（fail_closed 必须阻断，不得放行）body=%s",
			resp.StatusCode, readBody(t, resp))
	}
	detail := decodeGuardrailError(t, resp)
	if detail.Error.Type != "guardrail_unavailable" {
		t.Fatalf("error.type = %q, want guardrail_unavailable", detail.Error.Type)
	}
	if detail.Error.Code != http.StatusServiceUnavailable {
		t.Fatalf("error.code = %d, want 503", detail.Error.Code)
	}
	if detail.Error.GuardrailName != "pre-failing" {
		t.Fatalf("error.guardrail_name = %q, want pre-failing", detail.Error.GuardrailName)
	}
	if detail.Error.GuardrailKind != proxy.FailingKindName {
		t.Fatalf("error.guardrail_kind = %q, want %q", detail.Error.GuardrailKind, proxy.FailingKindName)
	}
	if calls := e.rec.Calls(); calls != 0 {
		t.Fatalf("上游调用次数 = %d, want 0（fail_closed 拦截下不得转发）", calls)
	}
}

// ---------------------------------------------------------------------------
// 11. post_call mask：客户端收到 mask_tag（§5.1 绑定要求）
// ---------------------------------------------------------------------------

// TestChatPostCallMaskRewritesResponse：上游响应含敏感串、post_call 返回 mask 时，
// 客户端收到的 body 必须是脱敏后的；上游只被调用一次，用量照常记 1 行 200。
func TestChatPostCallMaskRewritesResponse(t *testing.T) {
	const upstreamBody = `{"id":"chatcmpl-m","object":"chat.completion","model":"mock-a",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":"secret is topsecretvalue"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, upstreamBody))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name:     "post-mask",
		Hooks:    `["post_call"]`,
		Config:   `{"mask_tag":"[MASKED]","words":[{"value":"topsecretvalue","action":"mask"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, readBody(t, resp))
	}
	got := readBody(t, resp)
	if strings.Contains(got, "topsecretvalue") {
		t.Fatalf("客户端收到原文, 违反 mask 契约: %s", got)
	}
	if !strings.Contains(got, "[MASKED]") {
		t.Fatalf("客户端未收到 mask_tag: %s", got)
	}
	assertOutcome(t, resp, "mask")

	if calls := e.rec.Calls(); calls != 1 {
		t.Fatalf("上游调用次数 = %d, want 1", calls)
	}
	e.stopUsage()
	read := openReadDB(t, e.dsn)
	if n := countRows(t, read, &model.LLMUsageLog{}); n != 1 {
		t.Fatalf("用量行数 = %d, want 1", n)
	}
	row := latestUsageLog(t, read)
	if row.StatusCode != http.StatusOK {
		t.Fatalf("用量行 status_code = %d, want 200（mask 放行）", row.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// 12. post_call fail_closed → 503
// ---------------------------------------------------------------------------

// TestChatPostCallFailClosedRejects：上游已返回但 post_call 失败且 fail_closed 时
// 回 503，用量仍记 1 行（token 已消耗）。
func TestChatPostCallFailClosedRejects(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	proxy.CreateFailingGuardrailForTest(t, e.store, "post-failing", `["post_call"]`)
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body=%s)", resp.StatusCode, readBody(t, resp))
	}
	detail := decodeGuardrailError(t, resp)
	if detail.Error.Type != "guardrail_unavailable" {
		t.Fatalf("error.type = %q, want guardrail_unavailable", detail.Error.Type)
	}
	if calls := e.rec.Calls(); calls != 1 {
		t.Fatalf("上游调用次数 = %d, want 1", calls)
	}
	e.stopUsage()
	read := openReadDB(t, e.dsn)
	if n := countRows(t, read, &model.LLMUsageLog{}); n != 1 {
		t.Fatalf("用量行数 = %d, want 1（上游 token 已消耗）", n)
	}
	if row := latestUsageLog(t, read); row.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("用量行 status_code = %d, want 503", row.StatusCode)
	}
}
