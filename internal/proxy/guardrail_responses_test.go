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

// 本文件是护栏接入 Responses 数据面的黑盒用例（设计 §5.3、§5.6）：
// 经真实 HTTP 往返驱动 /v1/responses 与 GET /v1/responses/{id}，断言 pre_call 的
// block / mask / fail_closed、background 分支位置、三条 v1 已知限与无引擎时的兼容性。
//
// 夹具复用 guardrail_test.go 的 newGuardrailEnv 与 guardrail_sink_internal_test.go 导出的
// 测试辅助（CreateKeywordGuardrailForTest 显式写 FailureMode: "fail_closed"）。
// provider.SetAllowPrivateUpstreams 是包级全局开关，用例一律串行，禁止 t.Parallel。

import (
	"net/http"
	"strings"
	"testing"

	"aigate/internal/model"
	"aigate/internal/proxy"
)

// bindResponsesPassthrough 入库一个 openai-responses 模型并绑定到新密钥。
func bindResponsesPassthrough(t *testing.T, e *env) string {
	t.Helper()
	m := mustCreateProviderModel(t, e.store, newResponsesProviderModel("mock-responses", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
	return token
}

// ---------------------------------------------------------------------------
// 1. pre_call block：400 + 上游 0 次调用 + 护栏响应头
// ---------------------------------------------------------------------------

func TestResponsesPreCallBlock(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okResponsesBody))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "resp-pre-block", Hooks: `["pre_call"]`,
		Config: `{"words":[{"value":"forbidden","action":"block"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	token := bindResponsesPassthrough(t, e)

	resp := e.postResponses(t, token, `{"model":"mock-responses","input":"this is forbidden content"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", resp.StatusCode, readBody(t, resp))
	}
	detail := decodeGuardrailError(t, resp)
	if detail.Error.Type != "guardrail_violation" {
		t.Fatalf("error.type = %q, want guardrail_violation", detail.Error.Type)
	}
	if detail.Error.GuardrailName != "resp-pre-block" || detail.Error.GuardrailKind != "keyword" {
		t.Fatalf("error.name/kind = %q/%q", detail.Error.GuardrailName, detail.Error.GuardrailKind)
	}
	if detail.Error.Stage != "pre_call" {
		t.Fatalf("error.stage = %q, want pre_call", detail.Error.Stage)
	}
	if got := resp.Header.Get("X-AIGate-Guardrails"); got != "resp-pre-block" {
		t.Fatalf("X-AIGate-Guardrails = %q, want resp-pre-block", got)
	}
	assertOutcome(t, resp, "block")
	if calls := e.rec.Calls(); calls != 0 {
		t.Fatalf("上游调用次数 = %d, want 0（pre_call 拦截不应发起上游请求）", calls)
	}
}

// ---------------------------------------------------------------------------
// 2. pre_call mask：两条转发路径都从 reqBody 派生，上游只看到一次转换后的脱敏 body
// ---------------------------------------------------------------------------

// TestResponsesMaskUpstreamSeesMasked 同时钉住「mask 只原地改写 reqBody」与
// 「不额外调转换器（会双重转换）」：直通路径上游必须仍是 Responses 形状（无 messages），
// chat 转换路径上游必须是 chat 形状（无 input）且只被转换一次。
func TestResponsesMaskUpstreamSeesMasked(t *testing.T) {
	const requestBody = `{"model":"%s","input":"key is topsecretvalue ok",` +
		`"metadata":{"guardrails":["resp-pre-mask"],"trace":"keep-me"}}`

	newMaskEnv := func(t *testing.T, respond string) *env {
		t.Helper()
		e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, respond))
		proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
			Name: "resp-pre-mask", Hooks: `["pre_call"]`,
			Config: `{"mask_tag":"[MASKED]","words":[{"value":"topsecretvalue","action":"mask"}]}`,
		})
		proxy.ReloadGuardrailEngineForTest(t, eng)
		return e
	}

	t.Run("passthrough", func(t *testing.T) {
		e := newMaskEnv(t, okResponsesBody)
		token := bindResponsesPassthrough(t, e)
		resp := e.postResponses(t, token,
			strings.Replace(requestBody, "%s", "mock-responses", 1))
		defer resp.Body.Close()
		assertStatus(t, resp, http.StatusOK)
		// 响应侧 sink 接上后，Commit 的 post_call 结论（本例无响应侧护栏 → allow）
		// 覆盖 pre_call 的 mask，与 chat 入口同口径：Outcome 是最终裁决。
		assertOutcome(t, resp, "allow")
		if got := resp.Header.Get("X-AIGate-Guardrails"); got != "resp-pre-mask" {
			t.Fatalf("X-AIGate-Guardrails = %q, want resp-pre-mask（点名护栏已执行）", got)
		}
		up := e.rec.Body()
		if up == nil {
			t.Fatal("上游未收到可解析的 JSON body")
		}
		if _, exists := up["messages"]; exists {
			t.Fatalf("直通上游收到 chat messages，说明额外调了转换器（双重转换）: %v", up)
		}
		input, _ := up["input"].(string)
		if !strings.Contains(input, "[MASKED]") || strings.Contains(input, "topsecretvalue") {
			t.Fatalf("直通上游 input = %q, want 脱敏后整段", input)
		}
		metadata, ok := up["metadata"].(map[string]any)
		if !ok || metadata["trace"] != "keep-me" {
			t.Fatalf("上游 metadata = %#v, want 保留 trace", up["metadata"])
		}
		if _, exists := metadata["guardrails"]; exists {
			t.Fatal("metadata.guardrails 必须从转发 body 剥离")
		}
	})

	t.Run("chat-conversion", func(t *testing.T) {
		e := newMaskEnv(t, responsesOKChatBody)
		m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", e.upstream.URL))
		_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))
		resp := e.postResponses(t, token, strings.Replace(requestBody, "%s", "mock-a", 1))
		defer resp.Body.Close()
		assertStatus(t, resp, http.StatusOK)
		up := e.rec.Body()
		if up == nil {
			t.Fatal("上游未收到可解析的 JSON body")
		}
		if _, exists := up["input"]; exists {
			t.Fatalf("转换路径上游仍收到 Responses input，转换未生效: %v", up)
		}
		text := chatMessagesContain(t, up)
		if !strings.Contains(text, "[MASKED]") || strings.Contains(text, "topsecretvalue") {
			t.Fatalf("转换路径上游 messages = %q, want 脱敏后文本", text)
		}
	})
}

// ---------------------------------------------------------------------------
// 3. 已知限 1：background:true 只跑 pre_call，库里落的是响应原文
// ---------------------------------------------------------------------------

func TestResponsesBackgroundRunsPreCallOnly(t *testing.T) {
	// (a) pre_call 接在 background 分支之前：block 必须让 background:true 直接 400，
	//     且不落 queued 行、不发起上游调用。若接在 forwardResponsesWithFallback 里，
	//     background 会先返回 200 并建行，护栏完全不跑。
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, responsesOKChatBody))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "bg-pre-block", Hooks: `["pre_call"]`,
		Config: `{"words":[{"value":"forbidden","action":"block"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	token, _ := setupBackground(t, e)
	blocked := e.postResponses(t, token,
		`{"model":"mock-a","input":"this is forbidden content","background":true}`)
	if blocked.StatusCode != http.StatusBadRequest {
		t.Fatalf("background 请求 status = %d, want 400（pre_call 必须在 background 分支前）body=%s",
			blocked.StatusCode, readBody(t, blocked))
	}
	if detail := decodeGuardrailError(t, blocked); detail.Error.Type != "guardrail_violation" {
		t.Fatalf("error.type = %q, want guardrail_violation", detail.Error.Type)
	}
	if calls := e.rec.Calls(); calls != 0 {
		t.Fatalf("上游调用次数 = %d, want 0", calls)
	}
	if n := countRows(t, openReadDB(t, e.dsn), &model.ResponseState{}); n != 0 {
		t.Fatalf("response_states 行数 = %d, want 0（被拦截的请求不得建 queued 行）", n)
	}

	// (b) background:true 下 pre_call mask 生效，但 post_call 不改写落库内容：
	//     GET / 表里的 response_body 仍是上游原文。
	e2, eng2 := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, responsesOKChatBody))
	proxy.CreateKeywordGuardrailForTest(t, e2.store, proxy.KeywordGuardrailSpec{
		Name: "bg-pre-mask", Hooks: `["pre_call"]`,
		Config: `{"mask_tag":"[MASKED]","words":[{"value":"topsecretvalue","action":"mask"}]}`, BindSite: true,
	})
	proxy.CreateKeywordGuardrailForTest(t, e2.store, proxy.KeywordGuardrailSpec{
		Name: "bg-post-mask", Hooks: `["post_call"]`,
		Config: `{"mask_tag":"[MASKED]","words":[{"value":"hello there","action":"mask"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng2)
	token2, _ := setupBackground(t, e2)
	id, _ := postBackground(t, e2, token2, "key is topsecretvalue ok")
	final := waitResponseStatus(t, e2, token2, id, model.ResponseStateStatusCompleted)
	if got := responsesTextOf(final); got != "hello there" {
		t.Fatalf("GET 终态文本 = %q, want 原文 hello there（post_call 不改写落库内容）", got)
	}
	row, ok := storedResponse(t, e2, id)
	if !ok {
		t.Fatal("终态行不存在")
	}
	if !strings.Contains(string(row.ResponseBody), "hello there") || strings.Contains(string(row.ResponseBody), "[MASKED]") {
		t.Fatalf("表侧 response_body = %q, want 原文、不含 mask_tag", row.ResponseBody)
	}
	// pre_call 生效：后台任务从已脱敏的 reqBody 派生 chat body 发给上游。
	up := e2.rec.Body()
	text := chatMessagesContain(t, up)
	if !strings.Contains(text, "[MASKED]") || strings.Contains(text, "topsecretvalue") {
		t.Fatalf("后台上游 messages = %q, want pre_call 脱敏后的文本", text)
	}
}

// ---------------------------------------------------------------------------
// 4. 已知限 2：客户端已被 post_call 脱敏，但 store:true 的 GET 回放原文
//    （v1 明确不对落库内容做脱敏）。升级后的断言能区分「post_call 跑了但没改写」
//    与「post_call 根本没跑」——后者会让客户端也拿到原文，本用例必红。
// ---------------------------------------------------------------------------

func TestResponsesGetReplayNotMasked(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okResponsesBody))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "resp-post-mask", Hooks: `["post_call"]`,
		Config: `{"mask_tag":"[MASKED]","words":[{"value":"native answer","action":"mask"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	token := bindResponsesPassthrough(t, e)

	resp := e.postResponses(t, token, `{"model":"mock-responses","input":"hi","store":true}`)
	assertStatus(t, resp, http.StatusOK)
	// 客户端侧：响应侧护栏必须真的执行过（sink 接在降级循环之外、Commit 跑 After）。
	clientBody := readBody(t, resp)
	if strings.Contains(clientBody, "native answer") || !strings.Contains(clientBody, "[MASKED]") {
		t.Fatalf("客户端响应体 = %q, want post_call 已脱敏内容", clientBody)
	}
	assertOutcome(t, resp, "mask")
	out := decodeResponsesBody(t, clientBody)
	id, _ := out["id"].(string)
	if !strings.HasPrefix(id, "resp_") {
		t.Fatalf("response.id = %q, want 网关 resp_ id", id)
	}
	if n := countRows(t, openReadDB(t, e.dsn), &model.ResponseState{}); n != 1 {
		t.Fatalf("response_states 行数 = %d, want 1（store:true 应落库）", n)
	}

	replay := e.getResponse(t, token, id)
	assertStatus(t, replay, http.StatusOK)
	body := readBody(t, replay)
	if !strings.Contains(body, "native answer") {
		t.Fatalf("GET 回放体 = %q, want 上游原文（已知缺口：回放未脱敏内容）", body)
	}
	if strings.Contains(body, "[MASKED]") {
		t.Fatalf("GET 回放体被 post_call 脱敏了，与 v1 已知缺口不符: %q", body)
	}
}

// ---------------------------------------------------------------------------
// 5. 已知限 3：有状态请求会重复扫描历史（prepareResponsesState 在护栏之前拼 input）
// ---------------------------------------------------------------------------

func TestResponsesStatefulRescansHistory(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okResponsesBody))
	// 不绑站点：只有 metadata.guardrails 点名的那一轮才启用，首轮不受影响。
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "resp-history-block", Hooks: `["pre_call"]`,
		Config: `{"words":[{"value":"historytoken","action":"block"}]}`,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	token := bindResponsesPassthrough(t, e)

	first := e.postResponses(t, token, `{"model":"mock-responses","input":"historytoken here","store":true}`)
	assertStatus(t, first, http.StatusOK)
	firstBody := decodeResponsesBody(t, readBody(t, first))
	id, _ := firstBody["id"].(string)
	if !strings.HasPrefix(id, "resp_") {
		t.Fatalf("首轮 response.id = %q, want 网关 resp_ id", id)
	}

	// 本轮 input 不含 historytoken，命中的是父行 items 拼进来的历史：
	// 这是 v1 的已知缺口（每轮重扫全量历史），本用例把它钉成断言。
	next := e.postResponses(t, token,
		`{"model":"mock-responses","input":"hi","previous_response_id":"`+id+`",`+
			`"metadata":{"guardrails":["resp-history-block"]}}`)
	if next.StatusCode != http.StatusBadRequest {
		t.Fatalf("续接请求 status = %d, want 400（历史被 pre_call 重扫）body=%s",
			next.StatusCode, readBody(t, next))
	}
	if detail := decodeGuardrailError(t, next); detail.Error.Type != "guardrail_violation" {
		t.Fatalf("error.type = %q, want guardrail_violation", detail.Error.Type)
	}
	if calls := e.rec.Calls(); calls != 1 {
		t.Fatalf("上游调用次数 = %d, want 1（续接请求被 pre_call 拦截）", calls)
	}
}

// ---------------------------------------------------------------------------
// 6. fail_closed（ActionError）→ 503；引擎为 nil 时行为完全不变
// ---------------------------------------------------------------------------

func TestResponsesPreCallFailClosedRejects(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okResponsesBody))
	proxy.CreateFailingGuardrailForTest(t, e.store, "resp-pre-failing", `["pre_call"]`)
	proxy.ReloadGuardrailEngineForTest(t, eng)
	token := bindResponsesPassthrough(t, e)

	resp := e.postResponses(t, token, `{"model":"mock-responses","input":"must not reach upstream"}`)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503（fail_closed 必须阻断）body=%s",
			resp.StatusCode, readBody(t, resp))
	}
	if detail := decodeGuardrailError(t, resp); detail.Error.Type != "guardrail_unavailable" {
		t.Fatalf("error.type = %q, want guardrail_unavailable", detail.Error.Type)
	}
	if calls := e.rec.Calls(); calls != 0 {
		t.Fatalf("上游调用次数 = %d, want 0", calls)
	}
}

func TestResponsesNilEngineBehaviorUnchanged(t *testing.T) {
	// newEnv 不装配引擎，等价于未启用护栏的部署：连 metadata.guardrails 都不读不剥离。
	e := newEnv(t, respondConstantJSON(http.StatusOK, okResponsesBody))
	token := bindResponsesPassthrough(t, e)
	resp := e.postResponses(t, token,
		`{"model":"mock-responses","input":"hi","metadata":{"guardrails":["nope"]}}`)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Guardrails"); got != "" {
		t.Fatalf("未启用护栏时不应写 X-AIGate-Guardrails, got %q", got)
	}
	if got := resp.Header.Get("X-AIGate-Guardrail-Outcome"); got != "" {
		t.Fatalf("未启用护栏时不应写 X-AIGate-Guardrail-Outcome, got %q", got)
	}
	if got := resp.Header.Get("X-AIGate-Request-Id"); got != "" {
		t.Fatalf("未启用护栏时不应生成请求 ID, got %q", got)
	}
	metadata, ok := e.rec.Body()["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("上游 metadata = %#v, want 原样保留", e.rec.Body()["metadata"])
	}
	if _, exists := metadata["guardrails"]; !exists {
		t.Fatal("未启用护栏时 metadata.guardrails 必须原样转发")
	}
}
