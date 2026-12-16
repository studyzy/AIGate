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

// 本文件是护栏接入 /v1/messages 的黑盒用例（设计 §5.2、§5.6、§5.7）：
// 经真实 HTTP 往返驱动两条上游路径，断言上游收到的 body 已脱敏且无
// metadata.guardrails、post_call block 用 Anthropic 风格错误体、非护栏错误不被误改、
// 以及引擎为 nil 时行为完全不变。
//
// 夹具复用 guardrail_test.go 的 newGuardrailEnv 与 anthropic_testing_test.go 的
// Anthropic 模型/请求/错误体 helper；护栏行统一经 CreateKeywordGuardrailForTest
// 构造（该 helper 显式写 FailureMode=fail_closed）。

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"aigate/internal/guardrail"
	"aigate/internal/model"
	"aigate/internal/proxy"
)

// anthGuardrailMaskBody 是覆盖 system 两种形态之一的请求体：
// system blocks（带 cache_control）、text 块、tool_use.input 与 metadata.guardrails。
const anthGuardrailMaskBody = `{"model":"mock-claude","max_tokens":64,` +
	`"system":[{"type":"text","text":"sys topsecretvalue","cache_control":{"type":"ephemeral"}}],` +
	`"messages":[` +
	`{"role":"user","content":[{"type":"text","text":"user topsecretvalue","cache_control":{"type":"ephemeral"}}]},` +
	`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"lookup",` +
	`"input":{"q":"topsecretvalue"}}]},` +
	`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1",` +
	`"content":"result topsecretvalue"}]}],` +
	`"metadata":{"guardrails":["anth-mask"],"user_id":"u-1"}}`

// installAnthMaskGuardrail 入库一条站点级 pre_call mask 护栏并刷新引擎快照。
func installAnthMaskGuardrail(t *testing.T, e *env, eng *guardrail.Engine) {
	t.Helper()
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "anth-mask", Hooks: `["pre_call"]`,
		Config:   `{"mask_tag":"[MASKED]","words":[{"value":"topsecretvalue","action":"mask"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
}

// TestAnthropicPassthroughMask：Anthropic 上游直通路径拿到的 rawBody 已脱敏，
// 且 cache_control 等字段语义与 metadata.user_id 保真，metadata.guardrails 被剥离。
func TestAnthropicPassthroughMask(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okAnthropicMessage))
	installAnthMaskGuardrail(t, e, eng)
	m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postMessagesAPIKey(t, token, anthGuardrailMaskBody)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Guardrails"); got != "anth-mask" {
		t.Fatalf("X-AIGate-Guardrails = %q, want anth-mask", got)
	}

	raw := string(e.rec.RawBody())
	if strings.Contains(raw, "topsecretvalue") {
		t.Fatalf("上游收到的 rawBody 未脱敏: %s", raw)
	}
	if strings.Contains(raw, "guardrails") {
		t.Fatalf("上游收到的 rawBody 仍含 metadata.guardrails: %s", raw)
	}
	if !strings.Contains(raw, "[MASKED]") || !strings.Contains(raw, "cache_control") {
		t.Fatalf("上游收到的 rawBody 丢了脱敏标记或 cache_control: %s", raw)
	}

	up := e.rec.Body()
	if up == nil {
		t.Fatal("上游未收到可解析的 JSON body")
	}
	system := up["system"].([]any)
	if !bodyHasKey(system, "cache_control") {
		t.Fatalf("system 的 cache_control 丢失: %#v", system)
	}
	metadata, ok := up["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("metadata = %#v, want 保留非控制键", up["metadata"])
	}
	if _, exists := metadata["guardrails"]; exists {
		t.Fatal("metadata.guardrails 必须从转发 body 剥离")
	}
	if metadata["user_id"] != "u-1" {
		t.Fatalf("metadata.user_id = %#v, want u-1", metadata["user_id"])
	}

	// tool_use.input 是 JSON 文本化后扫描、再解析回对象的，形状不能变成字符串。
	messages := up["messages"].([]any)
	blocks := messages[1].(map[string]any)["content"].([]any)
	input := blocks[0].(map[string]any)["input"].(map[string]any)
	if input["q"] != "[MASKED]" {
		t.Fatalf("tool_use.input = %#v, want 脱敏后的对象", input)
	}
	if got := readBody(t, resp); got != okAnthropicMessage {
		t.Fatalf("直通响应未按原样回传: %q", got)
	}
}

// TestAnthropicConversionMask：OpenAI 兼容上游路径拿到的 rewrittenBody 由
// 新 rawBody → openAIBody → rewriteBodyForTarget 重新生成，因此同样已脱敏。
func TestAnthropicConversionMask(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okOpenAIChatForAnthropic))
	installAnthMaskGuardrail(t, e, eng)
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-gpt", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	// 转换路径用请求名 mock-gpt；system 换成字符串形态，覆盖 §5.2 两种 system 形状。
	const body = `{"model":"mock-gpt","max_tokens":64,"system":"sys topsecretvalue",` +
		`"messages":[{"role":"user","content":"user topsecretvalue"}],` +
		`"metadata":{"guardrails":["anth-mask"]}}`
	resp := e.postMessagesAPIKey(t, token, body)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)

	raw := string(e.rec.RawBody())
	if strings.Contains(raw, "topsecretvalue") || strings.Contains(raw, "guardrails") {
		t.Fatalf("OpenAI 上游收到的 body 未脱敏/未剥离控制键: %s", raw)
	}
	if !strings.Contains(raw, "[MASKED]") {
		t.Fatalf("OpenAI 上游收到的 body 没有 mask_tag: %s", raw)
	}
	up := e.rec.Body()
	if up == nil {
		t.Fatal("上游未收到可解析的 JSON body")
	}
	if up["model"] != "mock-gpt" {
		t.Fatalf("上游 body.model = %#v, want mock-gpt（rewriteBodyForTarget 重建）", up["model"])
	}
	if _, exists := up["metadata"]; exists {
		t.Fatalf("上游 body 不该带 metadata: %#v", up["metadata"])
	}
	text := chatMessagesContain(t, up)
	if strings.Contains(text, "topsecretvalue") || !strings.Contains(text, "[MASKED]") {
		t.Fatalf("上游 messages 文本 = %q, want 脱敏内容", text)
	}
	if got := readBody(t, resp); !strings.Contains(got, "hello from mock") {
		t.Fatalf("客户端响应 = %q, want 回译后的 Anthropic 响应", got)
	}
}

// TestAnthropicPostCallBlock：响应侧经 sink 的 After 判定，block 回 Anthropic 风格
// 400；上游仍被调用一次，用量按最终状态码 400 落库。
func TestAnthropicPostCallBlock(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okAnthropicMessage))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "anth-post-block", Hooks: `["post_call"]`,
		Config:   `{"words":[{"value":"hello from anthropic","action":"block"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postMessagesAPIKey(t, token, anthropicReq("mock-claude", 64))
	msg := assertAnthropicError(t, resp, http.StatusBadRequest, "invalid_request_error")
	if !strings.Contains(msg, "anth-post-block") {
		t.Fatalf("错误消息 = %q, want 含护栏名 anth-post-block", msg)
	}
	if got := resp.Header.Get("X-AIGate-Guardrail-Outcome"); got != "block" {
		t.Fatalf("X-AIGate-Guardrail-Outcome = %q, want block", got)
	}
	if calls := e.rec.Calls(); calls != 1 {
		t.Fatalf("上游调用次数 = %d, want 1", calls)
	}
	e.stopUsage()
	read := openReadDB(t, e.dsn)
	if n := countRows(t, read, &model.LLMUsageLog{}); n != 1 {
		t.Fatalf("用量行数 = %d, want 1（上游 token 已消耗）", n)
	}
	if row := latestUsageLog(t, read); row.StatusCode != http.StatusBadRequest {
		t.Fatalf("用量行 status_code = %d, want 400", row.StatusCode)
	}
}

// TestAnthropicNonGuardrailErrorUnchanged：适配器只改护栏错误体；
// 上游错误与降级循环的 502 仍是 Anthropic 原形状，不误伤。
func TestAnthropicNonGuardrailErrorUnchanged(t *testing.T) {
	const upstreamError = `{"type":"error","error":{"type":"api_error","message":"upstream boom"}}`
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusInternalServerError, upstreamError))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "anth-noop", Hooks: `["pre_call","post_call"]`,
		Config:   `{"words":[{"value":"never-matches-token","action":"block"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postMessagesAPIKey(t, token, anthropicReq("mock-claude", 64))
	body := readBody(t, resp)
	if body != upstreamError {
		t.Fatalf("非护栏错误体被改写: %q, want %q", body, upstreamError)
	}
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	var eb anthropicErrorBody
	if err := json.Unmarshal([]byte(body), &eb); err != nil {
		t.Fatalf("decode anthropic error body %q: %v", body, err)
	}
	if eb.Type != "error" || eb.Error.Type != "api_error" || eb.Error.Message != "upstream boom" {
		t.Fatalf("非护栏错误体形状被改写: %+v", eb)
	}
}

// TestAnthropicPostCallMaskRewritesResponse：响应侧 mask 回写的是 Anthropic
// 响应 JSON（content[*].text），不是 OpenAI 形状。
func TestAnthropicPostCallMaskRewritesResponse(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okAnthropicMessage))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "anth-post-mask", Hooks: `["post_call"]`,
		Config:   `{"mask_tag":"[MASKED]","words":[{"value":"hello from anthropic","action":"mask"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postMessagesAPIKey(t, token, anthropicReq("mock-claude", 64))
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	got := readBody(t, resp)
	if strings.Contains(got, "hello from anthropic") || !strings.Contains(got, "[MASKED]") {
		t.Fatalf("客户端收到未脱敏响应: %s", got)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if parsed["type"] != "message" {
		t.Fatalf("响应不再是 Anthropic message 形状: %s", got)
	}
	assertOutcome(t, resp, "mask")
}

// TestAnthropicPreCallBlock：pre_call 命中返回 Anthropic 风格 400，上游 0 次调用。
func TestAnthropicPreCallBlock(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okAnthropicMessage))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "anth-pre-block", Hooks: `["pre_call"]`,
		Config:   `{"words":[{"value":"forbidden","action":"block"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postMessagesAPIKey(t, token,
		`{"model":"mock-claude","max_tokens":64,"messages":[{"role":"user","content":"forbidden"}]}`)
	msg := assertAnthropicError(t, resp, http.StatusBadRequest, "invalid_request_error")
	if !strings.Contains(msg, "anth-pre-block") {
		t.Fatalf("错误消息 = %q, want 含护栏名", msg)
	}
	if calls := e.rec.Calls(); calls != 0 {
		t.Fatalf("上游调用次数 = %d, want 0", calls)
	}
}

// TestAnthropicPreCallFailClosed：护栏运行期失败且 fail_closed 时，pre_call 聚合出
// ActionError 必须回 503，绝不落到 allow 放行。
func TestAnthropicPreCallFailClosed(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okAnthropicMessage))
	proxy.CreateFailingGuardrailForTest(t, e.store, "anth-failing", `["pre_call"]`)
	proxy.ReloadGuardrailEngineForTest(t, eng)
	m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postMessagesAPIKey(t, token, anthropicReq("mock-claude", 64))
	assertAnthropicError(t, resp, http.StatusServiceUnavailable, "api_error")
	if calls := e.rec.Calls(); calls != 0 {
		t.Fatalf("上游调用次数 = %d, want 0（fail_closed 不得放行）", calls)
	}
}

// TestAnthropicNilEngineBehaviorUnchanged：引擎为 nil 时所有护栏步骤跳过，
// metadata.guardrails 按原样转发，且不写任何护栏响应头。
func TestAnthropicNilEngineBehaviorUnchanged(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okAnthropicMessage))
	m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postMessagesAPIKey(t, token,
		`{"model":"mock-claude","max_tokens":64,"messages":[{"role":"user","content":"hi"}],`+
			`"metadata":{"guardrails":["nope"]}}`)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	for _, key := range []string{"X-AIGate-Guardrails", "X-AIGate-Guardrail-Outcome", "X-AIGate-Request-Id"} {
		if got := resp.Header.Get(key); got != "" {
			t.Fatalf("未启用护栏时不应写 %s, got %q", key, got)
		}
	}
	up := e.rec.Body()
	metadata, ok := up["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("上游 metadata = %#v, want 原样转发", up["metadata"])
	}
	if _, exists := metadata["guardrails"]; !exists {
		t.Fatal("引擎为 nil 时不应剥离 metadata.guardrails（行为完全不变）")
	}
	if got := readBody(t, resp); got != okAnthropicMessage {
		t.Fatalf("响应体 = %q, want 上游原样内容", got)
	}
}

// TestAnthropicStreamingWithEngine：sink 挂在流式直通路径之外时必须逐字透传 SSE，
// 且流式 observe 不写 Outcome 头（§5.4，Task 20 的判据）。
func TestAnthropicStreamingWithEngine(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondSSE(anthropicSSEChunks))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "anth-stream-log", Hooks: `["pre_call"]`,
		Config:   `{"words":[{"value":"hi","action":"log"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postMessagesAPIKey(t, token,
		`{"model":"mock-claude","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Guardrails"); got != "anth-stream-log" {
		t.Fatalf("X-AIGate-Guardrails = %q, want anth-stream-log", got)
	}
	assertOutcome(t, resp, "")
	// 逐字透传，唯一例外是 message_start 里的 model 回显下游名（设计 §7）。
	want := strings.Replace(strings.Join(anthropicSSEChunks, ""), `"model":"mock"`, `"model":"mock-claude"`, 1)
	if got := readStreamBody(t, resp); got != want {
		t.Fatalf("流式响应体 = %q, want %q", got, want)
	}
}
