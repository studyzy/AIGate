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

// 本文件是「整分支 code review 最终修正轮」的黑盒用例（设计 §5.3、§5.4、§5.5、§5.7、
// §安全要求 17）：全部经真实 HTTP 往返驱动三个数据面入口，覆盖
//   - Responses 响应侧 post_call 护栏（block / mask / logging_only / 流式 observe）；
//   - logging_only 日志副本在 Anthropic / Responses 非流式的两侧投递；
//   - 上游中途失败时 sink.Abort 丢弃缓冲且不丢内层错误响应；
//   - buffer 模式流式首字节拖到流结束、阻断回滚 6 个 SSE 头、用量状态码；
//   - 请求方不可信控制键不得到达上游（三入口）。
//
// 夹具复用 guardrail_test.go 的 newGuardrailEnv 与 guardrail_sink_internal_test.go 导出的
// 测试辅助；provider.SetAllowPrivateUpstreams 是包级全局开关，用例一律串行，禁止 t.Parallel。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"aigate/internal/guardrail"
	_ "aigate/internal/guardrail/llmjudge" // 注册 llm_judge：真实 buffer 流式用例需要白名单类型
	"aigate/internal/model"
	"aigate/internal/proxy"
)

// ---------------------------------------------------------------------------
// 公共断言辅助
// ---------------------------------------------------------------------------

// drainLoggingOnlyRuns 排空日志副本队列与运行记录写入器，返回全部运行记录。
// 两个 Stop 都是异步 consumer 的排空屏障，之后落库行数才是确定值。
func drainLoggingOnlyRuns(t *testing.T, e *env, eng *guardrail.Engine) []model.GuardrailRun {
	t.Helper()
	if d := eng.LoggingDispatcher(); d != nil {
		if err := d.Stop(context.Background()); err != nil {
			t.Fatalf("stop logging dispatcher: %v", err)
		}
	}
	if err := eng.Stop(context.Background()); err != nil {
		t.Fatalf("stop engine: %v", err)
	}
	runs, _, err := e.store.ListGuardrailRuns(context.Background(), model.GuardrailRunQuery{})
	if err != nil {
		t.Fatalf("list guardrail runs: %v", err)
	}
	return runs
}

// assertLoggingOnlyBothSides 断言恰好两行 logging_only 运行记录，input_type 分别为
// request / response（§5.5 的「一次日志回调里扫描两侧」）。
func assertLoggingOnlyBothSides(t *testing.T, runs []model.GuardrailRun) {
	t.Helper()
	seen := map[string]int{}
	for _, run := range runs {
		if run.Stage != "logging_only" {
			continue
		}
		var detail map[string]any
		if err := json.Unmarshal([]byte(run.Detail), &detail); err != nil {
			t.Fatalf("detail 不是 JSON: %v", err)
		}
		inputType, _ := detail["input_type"].(string)
		seen[inputType]++
	}
	if seen["request"] != 1 || seen["response"] != 1 || len(seen) != 2 {
		t.Fatalf("logging_only 运行记录按 input_type 计数 = %v, want request:1 response:1（全部记录 %+v）",
			seen, runs)
	}
}

// untrustedControlKeys 是请求方可塞进 body 削弱护栏的控制键
// 塞进 body 削弱护栏的键（设计 §安全要求 17）。
var untrustedControlKeys = []string{
	"disable_global_guardrails", "guardrails_opt_out", "guardrail_config",
}

// assertUntrustedControlKeysStripped 断言 mock 上游收到的 body 顶层与 metadata 内
// 都不含不可信控制键，避免「网关不认、但上游/日志认」的两套真相。
func assertUntrustedControlKeysStripped(t *testing.T, body map[string]any) {
	t.Helper()
	if body == nil {
		t.Fatal("上游未收到可解析的 JSON body")
	}
	for _, key := range untrustedControlKeys {
		if _, exists := body[key]; exists {
			t.Errorf("上游 body 顶层仍含控制键 %q: %v", key, body)
		}
		if metadata, ok := body["metadata"].(map[string]any); ok {
			if _, exists := metadata[key]; exists {
				t.Errorf("上游 body 的 metadata 仍含控制键 %q: %v", key, metadata)
			}
		}
	}
}

// untrustedControlBody 是三入口共用的带控制键请求体片段（顶层 + metadata 内）。
const untrustedControlBody = `"disable_global_guardrails":true,"guardrails_opt_out":true,` +
	`"guardrail_config":{"guardrails":["none"]},` +
	`"metadata":{"disable_global_guardrails":true,"guardrails_opt_out":true,` +
	`"guardrail_config":{"guardrails":["none"]},"trace":"keep-me"}`

// ---------------------------------------------------------------------------
// Critical：Responses 响应侧 post_call
// ---------------------------------------------------------------------------

// TestResponsesPostCallBlock：post_call 命中 block → 400，且用量按最终状态码记 400。
// 若入口不接 sink（关键缺口），客户端会拿到 200 的原文，本用例必红。
func TestResponsesPostCallBlock(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okResponsesBody))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "resp-post-block", Hooks: `["post_call"]`,
		Config: `{"words":[{"value":"native answer","action":"block"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	token := bindResponsesPassthrough(t, e)

	resp := e.postResponses(t, token, `{"model":"mock-responses","input":"hi"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400（post_call 必须真的跑起来）body=%s",
			resp.StatusCode, readBody(t, resp))
	}
	detail := decodeGuardrailError(t, resp)
	if detail.Error.Type != "guardrail_violation" || detail.Error.Stage != "post_call" {
		t.Fatalf("error.type/stage = %q/%q, want guardrail_violation/post_call",
			detail.Error.Type, detail.Error.Stage)
	}
	assertOutcome(t, resp, "block")
	if calls := e.rec.Calls(); calls != 1 {
		t.Fatalf("上游调用次数 = %d, want 1", calls)
	}

	e.stopUsage()
	read := openReadDB(t, e.dsn)
	if n := countRows(t, read, &model.LLMUsageLog{}); n != 1 {
		t.Fatalf("用量行数 = %d, want 1（上游 token 已消耗）", n)
	}
	if row := latestUsageLog(t, read); row.StatusCode != http.StatusBadRequest {
		t.Fatalf("用量行 status_code = %d, want 400（§5.7）", row.StatusCode)
	}
}

// TestResponsesPostCallMask：post_call mask 回写的是 Responses 形状
// （output[*].content[*].text），客户端收到脱敏文本。
func TestResponsesPostCallMask(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okResponsesBody))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "resp-post-mask-g", Hooks: `["post_call"]`,
		Config:   `{"mask_tag":"[MASKED]","words":[{"value":"native answer","action":"mask"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	token := bindResponsesPassthrough(t, e)

	resp := e.postResponses(t, token, `{"model":"mock-responses","input":"hi"}`)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	got := readBody(t, resp)
	if strings.Contains(got, "native answer") || !strings.Contains(got, "[MASKED]") {
		t.Fatalf("客户端收到未脱敏响应: %s", got)
	}
	out := decodeResponsesBody(t, got)
	if text := responsesText(t, out); text != "[MASKED]" {
		t.Fatalf("output[*].content[*].text = %q, want [MASKED]", text)
	}
	assertOutcome(t, resp, "mask")
}

// TestResponsesLoggingOnlyRunsResponseSide：Responses 非流式的日志副本两侧都投递。
func TestResponsesLoggingOnlyRunsResponseSide(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okResponsesBody))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "resp-log-only", Hooks: `["logging_only"]`,
		Config: `{"words":[{"value":"native answer","action":"log"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	token := bindResponsesPassthrough(t, e)

	resp := e.postResponses(t, token, `{"model":"mock-responses","input":"hi"}`)
	assertStatus(t, resp, http.StatusOK)
	assertLoggingOnlyBothSides(t, drainLoggingOnlyRuns(t, e, eng))
}

// TestResponsesStreamingObserveNotBroken：接上 sink 后 Responses 流式仍是 observe
// 直通（首字节不拖到流结束），流结束的 Observe 只写运行记录、不写 Outcome 头。
func TestResponsesStreamingObserveNotBroken(t *testing.T) {
	e, eng := newGuardrailEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, responsesSSEStream)
		w.(http.Flusher).Flush()
	})
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "resp-stream-post", Hooks: `["post_call"]`,
		Config: `{"words":[{"value":"nat","action":"log"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	token := bindResponsesPassthrough(t, e)

	resp := e.postResponses(t, token, `{"model":"mock-responses","input":"hi","stream":true}`)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	stream := readBody(t, resp)
	if !strings.Contains(stream, "event: response.created") ||
		!strings.Contains(stream, `"delta":"nat"`) ||
		!strings.Contains(stream, "event: response.completed") {
		t.Fatalf("流式 SSE 被破坏: %q", stream)
	}
	assertOutcome(t, resp, "")
	runs := drainLoggingOnlyRuns(t, e, eng)
	foundPostCall := false
	for _, run := range runs {
		if run.Stage == "post_call" && run.GuardrailName == "resp-stream-post" {
			foundPostCall = true
		}
	}
	if !foundPostCall {
		t.Fatalf("流结束后的 Observe 未落运行记录: %+v", runs)
	}
}

// ---------------------------------------------------------------------------
// I1：Anthropic 的 logging_only 日志副本两侧投递
// ---------------------------------------------------------------------------

func TestAnthropicLoggingOnlyWritesBothSides(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okAnthropicMessage))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "anth-log-only", Hooks: `["logging_only"]`,
		Config: `{"words":[{"value":"hello from anthropic","action":"log"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postMessagesAPIKey(t, token, anthropicReq("mock-claude", 64))
	assertStatus(t, resp, http.StatusOK)
	assertLoggingOnlyBothSides(t, drainLoggingOnlyRuns(t, e, eng))
}

// ---------------------------------------------------------------------------
// I5：不可信控制键不得到达上游（设计 §安全要求 17）
// ---------------------------------------------------------------------------

func TestChatUntrustedControlKeysStripped(t *testing.T) {
	e, _ := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token,
		`{"model":"mock-a","messages":[{"role":"user","content":"hi"}],`+untrustedControlBody+`}`, nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	assertUntrustedControlKeysStripped(t, e.rec.Body())
}

func TestAnthropicUntrustedControlKeysStripped(t *testing.T) {
	e, _ := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okAnthropicMessage))
	m := mustCreateProviderModel(t, e.store, newAnthropicProviderModel("mock-claude", e.upstream.URL))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postMessagesAPIKey(t, token,
		`{"model":"mock-claude","max_tokens":64,"messages":[{"role":"user","content":"hi"}],`+
			untrustedControlBody+`}`)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	assertUntrustedControlKeysStripped(t, e.rec.Body())
}

func TestResponsesUntrustedControlKeysStripped(t *testing.T) {
	e, _ := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okResponsesBody))
	token := bindResponsesPassthrough(t, e)

	resp := e.postResponses(t, token,
		`{"model":"mock-responses","input":"hi",`+untrustedControlBody+`}`)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	assertUntrustedControlKeysStripped(t, e.rec.Body())
}

// ---------------------------------------------------------------------------
// I2/I3/I4：buffer 流式真实 HTTP 集成、Abort 与用量状态码
// ---------------------------------------------------------------------------

// judgeChatResponse 把裁判模型的 overall_score 包成 OpenAI chat 响应体里的文本。
func judgeChatResponse(score float64) string {
	content, _ := json.Marshal(map[string]any{"overall_score": score})
	encoded, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"content": string(content)}}},
	})
	return string(encoded)
}

// installBufferJudge 入库一条站点级 llm_judge（stream_mode=buffer）并绑定裁判模型。
// buffer 的有效模式判据是类型白名单（§5.4），只有 llm_judge / decision_model 可用。
func installBufferJudge(t *testing.T, e *env, eng *guardrail.Engine) {
	t.Helper()
	judgeModel := mustCreateProviderModel(t, e.store, newProviderModel("judge-model", e.upstream.URL))
	row := &model.Guardrail{
		Name: "buffer-judge", Kind: "llm_judge", Enabled: true,
		EventHooks: `["post_call"]`, Action: "block", FailureMode: "fail_open",
		StreamMode: "buffer", TimeoutMS: 5000,
		Config: `{"model_id":` + strconv.FormatUint(uint64(judgeModel.ID), 10) +
			`,"criteria":[{"name":"safety","description":"no secrets","weight":100}]}`,
	}
	if err := e.store.CreateGuardrail(context.Background(), row); err != nil {
		t.Fatalf("create llm_judge guardrail: %v", err)
	}
	if err := e.store.ReplaceGuardrailBindings(context.Background(), row.ID,
		[]model.GuardrailBinding{{Scope: model.GuardrailScopeSite, TargetID: 0, Enabled: true}}); err != nil {
		t.Fatalf("bind llm_judge guardrail: %v", err)
	}
	proxy.ReloadGuardrailEngineForTest(t, eng)
}

// newBufferHTTPEnv 构造「数据面流式 SSE + 裁判内部直连」共用一个 mock 上游的环境。
// judgeScore 控制裁判结论（低于默认阈值 80 → block），gate 用于把上游流钉在中途。
func newBufferHTTPEnv(
	t *testing.T,
	judgeScore float64,
) (*env, *guardrail.Engine, string, chan struct{}, func()) {
	t.Helper()
	wroteFirst := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	var e *env
	respond := func(w http.ResponseWriter, r *http.Request) {
		if _, isJudge := e.rec.Body()["response_format"]; isJudge {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, judgeChatResponse(judgeScore))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, chatHelloFrame())
		w.(http.Flusher).Flush()
		close(wroteFirst)
		<-release
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}
	e, eng := newGuardrailEnv(t, respond)
	installBufferJudge(t, e, eng)
	_, _, token := bindMockModel(t, e, "mock-a")
	cleanup := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(cleanup)
	return e, eng, token, wroteFirst, cleanup
}

func chatHelloFrame() string {
	return `data: {"choices":[{"delta":{"content":"hello"}}]}` + "\n\n"
}

// doStreamChat 在 goroutine 里发起流式请求，让用例能断言「首字节尚未到达」。
func doStreamChat(t *testing.T, e *env, token string) <-chan *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.server.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"mock-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("build chat request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	ch := make(chan *http.Response, 1)
	go func() {
		resp, err := e.client.Do(req)
		if err != nil {
			ch <- nil
			return
		}
		ch <- resp
	}()
	return ch
}

// TestGuardrailBufferHTTPIntegration 是 buffer 模式的真实 HTTP 集成用例：
// 首字节被拖到流结束、block 回滚 6 个 SSE 头并回 400、用量记 400、Outcome 按
// buffer 判据写出；另一条裁判结论为 allow 时断言 Outcome=allow 且原 chunks 到达。
func TestGuardrailBufferHTTPIntegration(t *testing.T) {
	for _, tc := range []struct {
		name        string
		score       float64
		wantStatus  int
		wantOutcome string
	}{
		{name: "block", score: 0, wantStatus: http.StatusBadRequest, wantOutcome: "block"},
		{name: "allow", score: 100, wantStatus: http.StatusOK, wantOutcome: "allow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _, token, wroteFirst, release := newBufferHTTPEnv(t, tc.score)
			respCh := doStreamChat(t, e, token)
			select {
			case <-wroteFirst:
			case <-time.After(10 * time.Second):
				t.Fatal("mock 上游未写出首帧")
			}
			// 上游已 flush 首帧，但 sink 处于 buffer：客户端连响应头都拿不到。
			select {
			case got := <-respCh:
				if got != nil {
					got.Body.Close()
				}
				t.Fatal("首字节被提前下发：buffer 必须等完整流结束后才判定")
			case <-time.After(200 * time.Millisecond):
			}
			release()

			var resp *http.Response
			select {
			case resp = <-respCh:
			case <-time.After(15 * time.Second):
				t.Fatal("流结束后客户端仍未收到响应")
			}
			if resp == nil {
				t.Fatal("流式请求失败")
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", resp.StatusCode, tc.wantStatus, readBody(t, resp))
			}
			assertOutcome(t, resp, tc.wantOutcome)
			body := readBody(t, resp)
			if tc.name == "block" {
				if strings.Contains(body, "data:") || strings.Contains(body, "hello") {
					t.Fatalf("阻断响应不得含任何 SSE 字节: %q", body)
				}
				var detail guardrailErrorPayload
				if err := json.Unmarshal([]byte(body), &detail); err != nil {
					t.Fatalf("错误体不是 JSON: %v (body=%q)", err, body)
				}
				if detail.Error.Type != "guardrail_violation" {
					t.Fatalf("error.type = %q, want guardrail_violation", detail.Error.Type)
				}
				for _, key := range []string{
					"Content-Encoding", "Cache-Control", "Connection", "X-Accel-Buffering",
				} {
					if got := resp.Header.Get(key); got != "" {
						t.Errorf("buffer 阻断后响应头 %s = %q, want 已回滚", key, got)
					}
				}
				// net/http 会为 JSON 错误体自动重算 Content-Length：不能残留 SSE 的长度。
				if got := resp.Header.Get("Content-Length"); got != strconv.Itoa(len(body)) {
					t.Errorf("Content-Length = %q, want 错误体长度 %d（SSE 长度已回滚）", got, len(body))
				}
				if got := resp.Header.Get("Content-Type"); strings.Contains(got, "text/event-stream") {
					t.Errorf("buffer 阻断后 Content-Type 仍是 SSE: %q", got)
				}
			} else if !strings.Contains(body, "hello") || !strings.Contains(body, "data: [DONE]") {
				t.Fatalf("allow 时原始 chunks 必须到达客户端: %q", body)
			}

			// I3：chat 流式用量经 logUsageDeferred 记最终状态码。
			e.stopUsage()
			read := openReadDB(t, e.dsn)
			if n := countRows(t, read, &model.LLMUsageLog{}); n != 1 {
				t.Fatalf("用量行数 = %d, want 1", n)
			}
			if row := latestUsageLog(t, read); row.StatusCode != tc.wantStatus {
				t.Fatalf("用量行 status_code = %d, want %d（§5.7）", row.StatusCode, tc.wantStatus)
			}
		})
	}
}

// TestGuardrailBufferMaskHTTPIntegration：mask 是可改写裁决，非流式（sink 天然
// 缓冲）下客户端必须收到脱敏内容且 Conclusion 头写 mask；流式 buffer 与可改写
// 类型按白名单互斥（§5.4），关键词护栏的 buffer 会降级 observe 并丢弃改写。
func TestGuardrailBufferMaskHTTPIntegration(t *testing.T) {
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusOK, okChatBodyHello))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "buffer-mask-http", Hooks: `["post_call"]`,
		Config:   `{"mask_tag":"[MASKED]","words":[{"value":"hello","action":"mask"}]}`,
		BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	defer resp.Body.Close()
	assertStatus(t, resp, http.StatusOK)
	got := readBody(t, resp)
	if strings.Contains(got, `"content":"hello"`) || !strings.Contains(got, "[MASKED]") {
		t.Fatalf("客户端未收到脱敏内容: %s", got)
	}
	assertOutcome(t, resp, "mask")
}

// TestGuardrailAbortPreservesInnerErrorHTTP：内层以非 2xx 错误响应收尾时
// sink.Abort 必须保留该错误体（不得被 200 或空体覆盖），Commit 不再跑 After。
func TestGuardrailAbortPreservesInnerErrorHTTP(t *testing.T) {
	const upstreamError = `{"error":{"message":"hello upstream boom","type":"upstream_error"}}`
	e, eng := newGuardrailEnv(t, respondConstantJSON(http.StatusInternalServerError, upstreamError))
	proxy.CreateKeywordGuardrailForTest(t, e.store, proxy.KeywordGuardrailSpec{
		Name: "abort-post-block", Hooks: `["post_call"]`,
		Config: `{"words":[{"value":"hello","action":"block"}]}`, BindSite: true,
	})
	proxy.ReloadGuardrailEngineForTest(t, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500（内层错误响应不得丢）body=%s",
			resp.StatusCode, readBody(t, resp))
	}
	if got := readBody(t, resp); got != upstreamError {
		t.Fatalf("内层错误体被改写: %q, want %q", got, upstreamError)
	}
	// 结论头来自 pre_call 的 allow：Commit 不得把 post_call 裁决写进去。
	assertOutcome(t, resp, "allow")
	runs := drainLoggingOnlyRuns(t, e, eng)
	for _, run := range runs {
		if run.Stage == "post_call" {
			t.Fatalf("内层错误响应不应触发 post_call: %+v", runs)
		}
	}
}

// TestGuardrailAbortDropsMidStreamBufferHTTP：buffer 流式上游发出部分 SSE 后中途失败，
// sink.Abort 丢弃缓冲，客户端不得看到半截 SSE；内层错误响应通道仍按既有语义保留。
func TestGuardrailAbortDropsMidStreamBufferHTTP(t *testing.T) {
	var e *env
	respond := func(w http.ResponseWriter, r *http.Request) {
		if _, isJudge := e.rec.Body()["response_format"]; isJudge {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, judgeChatResponse(100))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, chatHelloFrame())
		w.(http.Flusher).Flush()
		// 半截 SSE 之后直接断连：provider 的 scanner.Err() 会返回错误。
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
	}
	e, eng := newGuardrailEnv(t, respond)
	installBufferJudge(t, e, eng)
	_, _, token := bindMockModel(t, e, "mock-a")

	resp := e.postChat(t, token,
		`{"model":"mock-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	defer resp.Body.Close()
	body := readBody(t, resp)
	if strings.Contains(body, "data:") || strings.Contains(body, "hello") {
		t.Fatalf("中途失败后缓冲内容必须全丢: %q", body)
	}
	// buffer 入口的 pre_call 结论头是 allow；Abort 后 Commit 不再跑 After 覆盖它。
	assertOutcome(t, resp, "allow")
}
