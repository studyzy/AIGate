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

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"aigate/internal/model"
)

// 本文件覆盖高可用三层（L1 重试 / L2 熔断 / L3 fallback）以及它们必须遵守的三条硬约束：
//
//  1. 只在首字节写出之前换模型；
//  2. fallback 目标必须放得下同一份历史（按 context_window 过滤）；
//  3. 4xx 永不 fallback。
//
// 夹具说明：每个用例用两个独立的 mock 上游（primary / backup），靠 URL 区分，
// 这样「请求打到了谁」是可直接观测的事实，不需要靠日志推断。

// compatJSON 把兼容选项序列化成落库字符串。
func compatJSON(t *testing.T, o model.CompatOptions) string {
	t.Helper()
	raw, err := json.Marshal(o)
	if err != nil {
		t.Fatalf("marshal compat options: %v", err)
	}
	return string(raw)
}

// countingUpstream 是一个记录命中次数的 mock 上游；handler 决定每次怎么回。
type upstreamCounter struct {
	srv   *httptest.Server
	mu    sync.Mutex
	calls int
	// byModel 记录每个 model 名被命中的次数（用于断言「确实切到了备用模型」）。
	byModel map[string]int
}

func newCountingUpstream(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, n int)) *upstreamCounter {
	t.Helper()
	u := &upstreamCounter{byModel: map[string]int{}}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.calls++
		n := u.calls
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		name, _ := body["model"].(string)
		u.byModel[name]++
		u.mu.Unlock()
		handler(w, r, n)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *upstreamCounter) URL() string { return u.srv.URL }

func (u *upstreamCounter) Calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

func (u *upstreamCounter) CallsFor(modelID string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.byModel[modelID]
}

// failThenSucceed 让前 fail 次请求回 status，之后回 200。
func failThenSucceed(fail int, status int) func(http.ResponseWriter, *http.Request, int) {
	return func(w http.ResponseWriter, _ *http.Request, n int) {
		w.Header().Set("Content-Type", "application/json")
		if n <= fail {
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"upstream busy","type":"server_error"}}`)
			return
		}
		_, _ = fmt.Fprint(w, okChatBody)
	}
}

// newResilienceEnv 组装「primary + backup」两个上游的环境。
func newResilienceEnv(t *testing.T, primaryResp, backupResp func(http.ResponseWriter, *http.Request, int)) (*env, *upstreamCounter, *upstreamCounter) {
	t.Helper()
	primary := newCountingUpstream(t, primaryResp)
	backup := newCountingUpstream(t, backupResp)
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	return e, primary, backup
}

// withCompat 给模型配置写入兼容选项。
func withCompat(m *model.ProviderModel, compat string) *model.ProviderModel {
	m.CompatOptions = compat
	return m
}

// ---------------------------------------------------------------------------
// L1：首字节前重试
// ---------------------------------------------------------------------------

// TestResilience_L1_RetriesRetryableStatusThenSucceeds 断言 429 / 5xx 在首字节前重试，
// 且最终把成功的响应回给客户端（调用方看不到中间失败）。
func TestResilience_L1_RetriesRetryableStatusThenSucceeds(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, 529} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			e, upA, _ := newResilienceEnv(t, failThenSucceed(1, status), failThenSucceed(0, 0))
			m := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
				compatJSON(t, model.CompatOptions{MaxRetries: 2})))
			_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

			resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
			assertStatus(t, resp, http.StatusOK)
			if body := readBody(t, resp); !strings.Contains(body, "chatcmpl-1") {
				t.Fatalf("body = %s, want upstream success body", body)
			}
			if got := upA.Calls(); got != 2 {
				t.Fatalf("upstream calls = %d, want 2 (one failure + one retry)", got)
			}
		})
	}
}

// TestResilience_L1_DoesNotRetryClientErrors 断言 4xx 不重试：
// 请求本身有问题，重发只会把同一个错误再撞一次。
func TestResilience_L1_DoesNotRetryClientErrors(t *testing.T) {
	e, upA, _ := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":{"message":"bad request","type":"invalid_request_error"}}`)
		},
		failThenSucceed(0, 0))
	m := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{MaxRetries: 3})))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusBadRequest)
	_ = readBody(t, resp)
	if got := upA.Calls(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1 (4xx must not be retried)", got)
	}
}

// TestResilience_L1_RetryBudgetExhausted 断言重试次数用尽后把上游错误原样回写。
func TestResilience_L1_RetryBudgetExhausted(t *testing.T) {
	e, upA, _ := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"message":"still down"}}`)
		},
		failThenSucceed(0, 0))
	m := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{MaxRetries: 2})))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusServiceUnavailable)
	_ = readBody(t, resp)
	// max_retries=2 → 1 次首试 + 2 次重试 = 3 次。
	if got := upA.Calls(); got != 3 {
		t.Fatalf("upstream calls = %d, want 3", got)
	}
}

// TestResilience_L1_DisabledByDefault 断言未配置 max_retries 时行为与旧版本一致（只发一次）。
func TestResilience_L1_DisabledByDefault(t *testing.T) {
	e, upA, _ := newResilienceEnv(t, failThenSucceed(1, http.StatusInternalServerError), failThenSucceed(0, 0))
	m := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", upA.URL()))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusInternalServerError)
	_ = readBody(t, resp)
	if got := upA.Calls(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1 (retry must be opt-in)", got)
	}
}

// ---------------------------------------------------------------------------
// L3：fallback 换模型
// ---------------------------------------------------------------------------

// TestResilience_L3_FallsBackToBackupModel 断言 primary 不可用时切到绑定的 fallback 模型，
// 且响应头告知实际使用的模型。
func TestResilience_L3_FallsBackToBackupModel(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"message":"primary down"}}`)
		},
		failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	bm := mustCreateProviderModel(t, e.store, newProviderModel("mock-b", upB.URL()))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "mock-b" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want mock-b", got)
	}
	_ = readBody(t, resp)
	if upA.CallsFor("mock-a") != 1 {
		t.Fatalf("primary calls = %d, want 1", upA.CallsFor("mock-a"))
	}
	if upB.CallsFor("mock-b") != 1 {
		t.Fatalf("backup calls = %d, want 1", upB.CallsFor("mock-b"))
	}
}

// TestResilience_L3_NeverFallsBackOnClientError 断言 4xx 永不换模型：
// 请求本身有问题时换模型只会掩盖缺陷。
func TestResilience_L3_NeverFallsBackOnClientError(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":{"message":"400001 rejected","type":"invalid_request_error"}}`)
		},
		failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	bm := mustCreateProviderModel(t, e.store, newProviderModel("mock-b", upB.URL()))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusBadRequest)
	_ = readBody(t, resp)
	if upB.Calls() != 0 {
		t.Fatalf("backup calls = %d, want 0 (4xx must never fall back)", upB.Calls())
	}
}

// TestResilience_L3_RespectsContextWindow 断言 fallback 目标放不下同一份历史时被跳过：
// 切到小窗口模型只会立刻再失败一次。
func TestResilience_L3_RespectsContextWindow(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = fmt.Fprint(w, `{"error":{"message":"primary down"}}`)
		},
		failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	backupModel := newProviderModel("mock-b", upB.URL())
	backupModel.ContextWindow = 8 // 远小于本次输入估算，必然放不下
	bm := mustCreateProviderModel(t, e.store, backupModel)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	// 输入足够长，保证估算 token 数远超 8。
	long := strings.Repeat("hello world ", 400)
	body := `{"model":"mock-a","messages":[{"role":"user","content":"` + long + `"}]}`
	resp := e.postChat(t, token, body, nil)
	// 链用尽：回写最后一次失败。
	assertStatus(t, resp, http.StatusBadGateway)
	_ = readBody(t, resp)
	if upB.Calls() != 0 {
		t.Fatalf("backup calls = %d, want 0 (context window too small)", upB.Calls())
	}
}

// TestResilience_L3_DisabledByDefault 断言未开启 fallback 时不换模型。
func TestResilience_L3_DisabledByDefault(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"message":"primary down"}}`)
		},
		failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, newProviderModel("mock-a", upA.URL()))
	bm := mustCreateProviderModel(t, e.store, newProviderModel("mock-b", upB.URL()))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusServiceUnavailable)
	_ = readBody(t, resp)
	if upB.Calls() != 0 {
		t.Fatalf("backup calls = %d, want 0 (fallback must be opt-in)", upB.Calls())
	}
}

// TestResilience_L3_StreamFallsBackBeforeFirstByte 断言流式请求在首字节之前失败时可以换模型，
// 且换模型后客户端只收到**一个**起始事件序列（协议不被破坏）。
func TestResilience_L3_StreamFallsBackBeforeFirstByte(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"message":"primary down"}}`)
		},
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\","+
				"\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\","+
				"\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],"+
				"\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		})
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	bm := mustCreateProviderModel(t, e.store, newProviderModel("mock-b", upB.URL()))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	body := `{"model":"mock-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp := e.postChat(t, token, body, nil)
	assertStatus(t, resp, http.StatusOK)
	stream := readBody(t, resp)
	if !strings.Contains(stream, `"content":"hi"`) {
		t.Fatalf("stream = %s, want backup model content", stream)
	}
	if upB.CallsFor("mock-b") != 1 {
		t.Fatalf("backup calls = %d, want 1", upB.CallsFor("mock-b"))
	}
}

// TestResilience_L3_StreamNeverFallsBackAfterFirstByte 断言流式写出内容后断流绝不换模型：
// 换模型会产生第二个起始事件，客户端的 SSE 状态机会坏掉。
func TestResilience_L3_StreamNeverFallsBackAfterFirstByte(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\","+
				"\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"partial\"}}]}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			// 写出内容后强行断开：模拟上游中途崩溃。
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		},
		failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	bm := mustCreateProviderModel(t, e.store, newProviderModel("mock-b", upB.URL()))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	body := `{"model":"mock-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp := e.postChat(t, token, body, nil)
	stream := readBody(t, resp)
	if !strings.Contains(stream, "partial") {
		t.Fatalf("stream = %s, want the partial content already written", stream)
	}
	if upB.Calls() != 0 {
		t.Fatalf("backup calls = %d, want 0 (must not fall back after first byte)", upB.Calls())
	}
}

// TestResilience_L3_ChainExhausted 断言所有候选都失败时回写最后一次错误，而不是静默成功。
func TestResilience_L3_ChainExhausted(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"message":"a down"}}`)
		},
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = fmt.Fprint(w, `{"error":{"message":"b down"}}`)
		})
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	bm := mustCreateProviderModel(t, e.store, newProviderModel("mock-b", upB.URL()))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusBadGateway)
	if body := readBody(t, resp); !strings.Contains(body, "b down") {
		t.Fatalf("body = %s, want the last failure", body)
	}
	if upA.Calls() != 1 || upB.Calls() != 1 {
		t.Fatalf("calls = primary %d / backup %d, want 1 / 1", upA.Calls(), upB.Calls())
	}
}

// TestResilience_L3_FallbackSkipsDecisionModels 断言决策协议模型不会被选作 fallback 目标。
func TestResilience_L3_FallbackSkipsDecisionModels(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"message":"primary down"}}`)
		},
		failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	decision := newProviderModel("mock-decision", upB.URL())
	decision.ModelType = model.ModelTypeDecisions
	dm := mustCreateProviderModel(t, e.store, decision)
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, dm)

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusServiceUnavailable)
	_ = readBody(t, resp)
	if upB.Calls() != 0 {
		t.Fatalf("backup calls = %d, want 0 (decision model must be skipped)", upB.Calls())
	}
}

// ---------------------------------------------------------------------------
// L2：熔断
// ---------------------------------------------------------------------------

// TestResilience_L2_BreakerSkipsOpenModel 断言连续失败打开熔断后，该模型不再被尝试，
// 请求直接落到下一个候选（避免把请求打进一个已经挂掉的上游）。
func TestResilience_L2_BreakerSkipsOpenModel(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"message":"primary down"}}`)
		},
		failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{
			Fallback:         model.FallbackOn,
			BreakerThreshold: 2,
		})))
	bm := mustCreateProviderModel(t, e.store, newProviderModel("mock-b", upB.URL()))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	// 第一次：primary 失败一次 → 切 backup 成功（熔断计数 1）。
	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	// 第二次：primary 再失败一次 → 熔断打开（阈值 2）→ 切 backup 成功。
	resp = e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	// 第三次：熔断已开 → primary 不再被打，直接走 backup。
	before := upA.Calls()
	resp = e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)
	if upA.Calls() != before {
		t.Fatalf("primary calls grew from %d to %d, want no call while breaker is open",
			before, upA.Calls())
	}
	if upB.CallsFor("mock-b") != 3 {
		t.Fatalf("backup calls = %d, want 3", upB.CallsFor("mock-b"))
	}
	// 第三次的主模型一次都没被打：这次请求实际跑的是兜底模型，响应头必须如实写出它。
	// 判据是「是不是主模型」而不是循环次数——熔断跳过主模型时循环次数仍为 0，
	// 按次数判会把这次切换记成「没换过模型」，调用方与排障都看不到换过。
	if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "mock-b" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want mock-b (a model skipped by an open breaker is still a switch)", got)
	}
}

// TestResilience_L2_BreakerSkippedModelReportsFallbackOnEveryIngress 断言主模型被熔断跳过时，
// 三条入口都如实回写 X-AIGate-Fallback-Model：chat / responses / messages 各发一次，
// 主模型一次都不被打，兜底模型接手。
func TestResilience_L2_BreakerSkippedModelReportsFallbackOnEveryIngress(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"message":"primary down"}}`)
		},
		failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn, BreakerThreshold: 1})))
	bm := mustCreateProviderModel(t, e.store, newProviderModel("mock-b", upB.URL()))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	// 第一次：主模型失败一次即打开熔断（阈值 1），随后切到兜底模型成功。
	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	_ = readBody(t, resp)

	// 之后主模型不再被打；三条入口的第一次尝试都是兜底模型，头必须写出来。
	before := upA.Calls()
	for name, call := range map[string]func() *http.Response{
		"chat":      func() *http.Response { return e.postChat(t, token, reqWithModel("mock-a"), nil) },
		"responses": func() *http.Response { return e.postResponses(t, token, `{"model":"mock-a","input":"hi"}`) },
		"messages":  func() *http.Response { return e.postMessagesBearer(t, token, anthropicReq("mock-a", 64)) },
	} {
		resp := call()
		assertStatus(t, resp, http.StatusOK)
		if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "mock-b" {
			t.Fatalf("%s ingress: X-AIGate-Fallback-Model = %q, want mock-b (a skipped primary is still a switch)", name, got)
		}
		_ = readBody(t, resp)
	}
	if upA.Calls() != before {
		t.Fatalf("primary calls grew from %d to %d, want no call while the breaker is open", before, upA.Calls())
	}
}

// TestResilience_L2_SuccessResetsBreaker 断言一次成功会清空失败计数
// （偶发抖动不会累积成熔断）。
func TestResilience_L2_SuccessResetsBreaker(t *testing.T) {
	e, upA, _ := newResilienceEnv(t, failThenSucceed(0, 0), failThenSucceed(0, 0))
	m := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{BreakerThreshold: 2})))
	_, token := mustCreateKey(t, e.store, e.user.ID, 0, primary(m.ID, 0))

	for i := 0; i < 5; i++ {
		resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
		assertStatus(t, resp, http.StatusOK)
		_ = readBody(t, resp)
	}
	if upA.Calls() != 5 {
		t.Fatalf("primary calls = %d, want 5 (breaker must stay closed)", upA.Calls())
	}
}

// ---------------------------------------------------------------------------
// compat_options 校验
// ---------------------------------------------------------------------------

// TestResilience_CompatOptionsValidation 断言新字段的取值范围在管理面就被拒绝。
func TestResilience_CompatOptionsValidation(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"unknown fallback", `{"fallback":"maybe"}`},
		{"negative threshold", `{"breaker_threshold":-1}`},
		{"threshold too large", `{"breaker_threshold":1000}`},
		{"cooldown without threshold", `{"breaker_cooldown_seconds":30}`},
		{"cooldown too large", `{"breaker_threshold":3,"breaker_cooldown_seconds":100000}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := model.ParseCompatOptions([]byte(tc.raw)); err == nil {
				t.Fatalf("ParseCompatOptions(%s) = nil error, want rejection", tc.raw)
			}
		})
	}
	valid := []string{
		`{"fallback":"on"}`,
		`{"fallback":"off"}`,
		`{"breaker_threshold":3}`,
		`{"breaker_threshold":3,"breaker_cooldown_seconds":60}`,
	}
	for _, raw := range valid {
		if _, err := model.ParseCompatOptions([]byte(raw)); err != nil {
			t.Fatalf("ParseCompatOptions(%s) = %v, want nil", raw, err)
		}
	}
}

// ---------------------------------------------------------------------------
// X-AIGate-Fallback-Model 响应头必须覆盖每一个入口与每一条路线
// ---------------------------------------------------------------------------

// TestResilience_FallbackHeaderOnStreamingChat 断言流式 chat 换模型后也回写响应头。
//
// 响应头只能在首字节写出之前设置，因此实现必须在**尝试之前**就写，而不是等成功收尾时补——
// 流式路线一旦开始写 SSE 就没有机会再改 header 了。
func TestResilience_FallbackHeaderOnStreamingChat(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"message":"primary down"}}`)
		},
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\","+
				"\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		})
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	bm := mustCreateProviderModel(t, e.store, newProviderModel("mock-b", upB.URL()))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	body := `{"model":"mock-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp := e.postChat(t, token, body, nil)
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "mock-b" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want mock-b (streaming fallback must report the model used)", got)
	}
	_ = readBody(t, resp)
}

// TestResilience_FallbackHeaderOnResponsesIngress 断言 /v1/responses 入口换模型后也回写响应头。
func TestResilience_FallbackHeaderOnResponsesIngress(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"message":"primary down"}}`)
		},
		failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	bm := mustCreateProviderModel(t, e.store, newProviderModel("mock-b", upB.URL()))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	resp := e.postResponses(t, token, `{"model":"mock-a","input":"hi"}`)
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "mock-b" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want mock-b (responses ingress fallback must report the model used)", got)
	}
	_ = readBody(t, resp)
	if upB.CallsFor("mock-b") != 1 {
		t.Fatalf("backup calls = %d, want 1", upB.CallsFor("mock-b"))
	}
}

// TestResilience_FallbackHeaderOnAnthropicIngress 断言 /v1/messages 入口换模型后也回写响应头。
func TestResilience_FallbackHeaderOnAnthropicIngress(t *testing.T) {
	e, upA, upB := newResilienceEnv(t,
		func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"message":"primary down"}}`)
		},
		failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	bm := mustCreateProviderModel(t, e.store, newProviderModel("mock-b", upB.URL()))
	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bm)

	resp := e.postMessagesBearer(t, token, anthropicReq("mock-a", 64))
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "mock-b" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want mock-b (anthropic ingress fallback must report the model used)", got)
	}
	_ = readBody(t, resp)
	if upB.CallsFor("mock-b") != 1 {
		t.Fatalf("backup calls = %d, want 1", upB.CallsFor("mock-b"))
	}
}

// ---------------------------------------------------------------------------
// L3 候选集内 fallback：链的来源是本次解析出的 primary.Candidates
// ---------------------------------------------------------------------------

// newOrderRecorder 返回一个记录「上游收到的 model 名顺序」的 mock 上游。
// 多个候选共用一个上游时靠 body.model 区分依次打到了谁，用于钉住尝试顺序。
func newOrderRecorder(t *testing.T, status int) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		name, _ := body["model"].(string)
		mu.Lock()
		seen = append(seen, name)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, `{"error":{"message":"upstream down"}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// failAll 是恒定失败的 mock 上游处理器。
func failAll(status int, message string) func(w http.ResponseWriter, r *http.Request, n int) {
	return func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":{"message":%q}}`, message)
	}
}

// TestFallbackUsesCandidateSet 断言同一次请求内换模型只沿本次解析出的候选集走，
// 不会漂到该密钥绑定的其它下游名。
func TestFallbackUsesCandidateSet(t *testing.T) {
	e, upA, upB := newResilienceEnv(t, failAll(http.StatusServiceUnavailable, "primary down"), failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	bm := mustCreateProviderModel(t, e.store, newProviderModel("mock-b", upB.URL()))
	// 诱饵：该密钥也绑定了另一个下游名 mock-decoy，它不是本次候选集里的边。
	decoy := mustCreateProviderModel(t, e.store, newProviderModel("mock-decoy", upB.URL()))

	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	svc := mustAddCandidateService(t, e.store, "mock-a", pm, bm)
	decoySvc := mustAddCandidateService(t, e.store, "mock-decoy", decoy)
	mustBindServiceModels(t, e.store, key.ID, svc.ID, decoySvc.ID)

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "mock-b" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want mock-b (fallback must stay inside the resolved candidate set)", got)
	}
	// X-AIGate-Routed-Model 的语义是「本次实际选中的上游 model_id」：换了模型就必须跟着换。
	if got := resp.Header.Get("X-AIGate-Routed-Model"); got != "mock-b" {
		t.Fatalf("X-AIGate-Routed-Model = %q, want mock-b (the routed header follows the model actually used)", got)
	}
	_ = readBody(t, resp)
	if upB.CallsFor("mock-b") != 1 {
		t.Fatalf("backup calls = %d, want 1", upB.CallsFor("mock-b"))
	}
	if upB.CallsFor("mock-decoy") != 0 {
		t.Fatalf("decoy calls = %d, want 0 (other bound downstream names are not fallback candidates)",
			upB.CallsFor("mock-decoy"))
	}
}

// TestFallbackExcludesSelectedPrimary 断言已选中的 provider_model_id 不会被当成兜底目标重试。
//
// 首候选的凭据不可用 → 解析链顺延到候选集里的第二个上游（选中它）；它失败后链上只剩它
// 自己，因此它总共只被打一次。若排除逻辑按绑定顺序而不是 provider_model_id 判定，
// 它会在同一次请求里被重试第二次。
func TestFallbackExcludesSelectedPrimary(t *testing.T) {
	e, upA, upB := newResilienceEnv(t, failThenSucceed(0, 0),
		failAll(http.StatusServiceUnavailable, "selected down"))
	broken := mustCreateProviderModel(t, e.store, newProviderModel("mock-broken", upA.URL()))
	selected := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-selected", upB.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	if _, err := e.store.UpdateCredential(ctx(), broken.CredentialID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable credential: %v", err)
	}

	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", broken, selected)

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusServiceUnavailable)
	_ = readBody(t, resp)
	if got := upB.CallsFor("mock-selected"); got != 1 {
		t.Fatalf("selected model calls = %d, want 1 (the selected provider model must not be retried as a fallback)", got)
	}
	if got := upA.Calls(); got != 0 {
		t.Fatalf("credential-disabled candidate calls = %d, want 0", got)
	}
}

// TestFallbackSkipsUnresolvableCandidate 断言候选的凭据不可用（解析失败）时跳过该候选、
// 继续沿链尝试，而不是中断整条链。
func TestFallbackSkipsUnresolvableCandidate(t *testing.T) {
	e, upA, upC := newResilienceEnv(t, failAll(http.StatusServiceUnavailable, "primary down"), failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	broken := mustCreateProviderModel(t, e.store, newProviderModel("mock-broken", upC.URL()))
	third := mustCreateProviderModel(t, e.store, newProviderModel("mock-c", upC.URL()))
	if _, err := e.store.UpdateCredential(ctx(), broken.CredentialID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable credential: %v", err)
	}

	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, broken, third)

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "mock-c" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want mock-c (an unresolvable candidate must be skipped)", got)
	}
	_ = readBody(t, resp)
	if upC.CallsFor("mock-c") != 1 {
		t.Fatalf("third candidate calls = %d, want 1", upC.CallsFor("mock-c"))
	}
	if upC.CallsFor("mock-broken") != 0 {
		t.Fatalf("unresolvable candidate calls = %d, want 0", upC.CallsFor("mock-broken"))
	}
}

// TestFallbackStableOrder 断言链的顺序由 (priority, provider_model_id) 决定：
// 与关联边写入顺序、边 ID 都无关。四个候选全部失败，靠上游收到的 model 顺序钉住尝试序列。
func TestFallbackStableOrder(t *testing.T) {
	e := newEnv(t, respondConstantJSON(http.StatusOK, okChatBody))
	// 共用同一个上游，靠 body.model 记录实际尝试顺序。
	srv, order := newOrderRecorder(t, http.StatusServiceUnavailable)
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-p", srv.URL),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	c1 := mustCreateProviderModel(t, e.store, newProviderModel("mock-c1", srv.URL))
	c2 := mustCreateProviderModel(t, e.store, newProviderModel("mock-c2", srv.URL))
	c3 := mustCreateProviderModel(t, e.store, newProviderModel("mock-c3", srv.URL))

	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	// 写入顺序与期望顺序刻意不同：mock-c1 最后，mock-c2 最先。
	svc := mustAddCandidateService(t, e.store, "mock-p")
	mustAddTarget(t, e.store, svc.ID, pm.ID, -1)
	mustAddTarget(t, e.store, svc.ID, c1.ID, 2)
	mustAddTarget(t, e.store, svc.ID, c2.ID, 0)
	mustAddTarget(t, e.store, svc.ID, c3.ID, 1)
	mustBindServiceModels(t, e.store, key.ID, svc.ID)

	resp := e.postChat(t, token, reqWithModel("mock-p"), nil)
	assertStatus(t, resp, http.StatusServiceUnavailable)
	_ = readBody(t, resp)
	got := order()
	want := []string{"mock-p", "mock-c2", "mock-c3", "mock-c1"}
	if len(got) != len(want) {
		t.Fatalf("attempted models = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("attempted models = %v, want %v (order must be (priority, provider_model_id))", got, want)
		}
	}
}

// TestFallbackFiltersByContextWindow 断言兜底目标放不下同一份历史时被跳过：
// 过滤用的是候选集自带的 ContextWindow（转换 Resolved 之前就要判定）。
func TestFallbackFiltersByContextWindow(t *testing.T) {
	e, upA, upB := newResilienceEnv(t, failAll(http.StatusServiceUnavailable, "primary down"),
		failThenSucceed(0, 0))
	pm := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-a", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	small := newProviderModel("mock-small", upB.URL())
	small.ContextWindow = 8
	bs := mustCreateProviderModel(t, e.store, small)

	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", pm, bs)

	long := strings.Repeat("hello world ", 400)
	body := `{"model":"mock-a","messages":[{"role":"user","content":"` + long + `"}]}`
	resp := e.postChat(t, token, body, nil)
	assertStatus(t, resp, http.StatusServiceUnavailable)
	_ = readBody(t, resp)
	if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want empty (a too-small window is never a fallback target)", got)
	}
	if upB.Calls() != 0 {
		t.Fatalf("small-window candidate calls = %d, want 0", upB.Calls())
	}
}

// TestFallbackSwitchBelongsToSelectedProviderModel 断言「换不换模型」的开关取自**本次选中的
// provider model** 的 compat_options：首选上游凭据不可用被顺延后，开关必须是顺延后那个上游的。
func TestFallbackSwitchBelongsToSelectedProviderModel(t *testing.T) {
	e, upA, upB := newResilienceEnv(t, failThenSucceed(0, 0),
		failAll(http.StatusServiceUnavailable, "selected down"))
	upC := newCountingUpstream(t, failThenSucceed(0, 0))
	// 首选：fallback 关闭 + 凭据不可用 → 被顺延，不参与本次转发。
	first := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-first", upA.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOff})))
	if _, err := e.store.UpdateCredential(ctx(), first.CredentialID, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("disable credential: %v", err)
	}
	// 顺延后选中的上游：fallback 开启 → 它失败后应当继续换模型。
	selected := mustCreateProviderModel(t, e.store, withCompat(newProviderModel("mock-selected", upB.URL()),
		compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn})))
	third := mustCreateProviderModel(t, e.store, newProviderModel("mock-third", upC.URL()))

	key, token := mustCreateKey(t, e.store, e.user.ID, 0)
	seedCandidateChain(t, e.store, key, "mock-a", first, selected, third)

	resp := e.postChat(t, token, reqWithModel("mock-a"), nil)
	assertStatus(t, resp, http.StatusOK)
	if got := resp.Header.Get("X-AIGate-Fallback-Model"); got != "mock-third" {
		t.Fatalf("X-AIGate-Fallback-Model = %q, want mock-third (the switch belongs to the selected provider model)",
			got)
	}
	_ = readBody(t, resp)
	if upC.CallsFor("mock-third") != 1 {
		t.Fatalf("third candidate calls = %d, want 1", upC.CallsFor("mock-third"))
	}
}

// TestTwoBreakersStaySeparate 断言两套熔断器互不干扰：
// modelBreakers 按 provider model 隔离转发尝试，routerBreakers 按下游模型隔离决策模型调用。
func TestTwoBreakersStaySeparate(t *testing.T) {
	t.Run("provider breaker open keeps decision calls", func(t *testing.T) {
		// 决策模型固定选 bad-model：先失败一次打开它的 modelBreakers，再靠 fallback 落到 good-model。
		a := newAutoEnv(t, respondConstantJSON(http.StatusOK,
			`{"model":"decider","answers":[{"type":"choice","name":"auto","choice":"bad-model"}]}`))
		decider := a.mustCreateDecisionModel(t, "decider")
		badUp, _ := startUpstream(t, respondConstantJSON(http.StatusServiceUnavailable,
			`{"error":{"message":"bad upstream down"}}`))
		bad := mustCreateProviderModel(t, a.store, withCompat(newProviderModel("bad-model", badUp.URL),
			compatJSON(t, model.CompatOptions{Fallback: model.FallbackOn, BreakerThreshold: 1})))
		good := a.mustCreateChatModel(t, "good-model")
		svc := a.mustCreateService(t, "svc", decider.ID)
		a.addTarget(t, svc, bad.ID, 0)
		a.addTarget(t, svc, good.ID, 1)
		_, token := a.bindKey(t, svc.ID)

		for i := 0; i < 2; i++ {
			resp := a.postChat(t, token, strings.Replace(multiTurnBody, "%s", "svc", 1), nil)
			assertStatus(t, resp, http.StatusOK)
			_ = readBody(t, resp)
		}
		// 第二次请求时 bad-model 的 modelBreakers 已打开，但决策调用（routerBreakers 维度）
		// 不该被它影响：决策模型每次请求都被问过。
		if got := a.decRec.Calls(); got != 2 {
			t.Fatalf("decision calls = %d, want 2 (the provider breaker must not gate the decision model)", got)
		}
	})

	t.Run("router breaker open keeps provider attempts", func(t *testing.T) {
		a := newAutoEnv(t, respondConstantJSON(http.StatusServiceUnavailable,
			`{"error":{"message":"decider down"}}`))
		decider := a.mustCreateDecisionModel(t, "decider")
		cheap := a.mustCreateChatModel(t, "cheap-model")
		strong := a.mustCreateChatModel(t, "strong-model")
		svc := a.mustCreateService(t, "svc", decider.ID)
		a.addTarget(t, svc, cheap.ID, 0)
		a.addTarget(t, svc, strong.ID, 1)
		_, token := a.bindKey(t, svc.ID)

		for i := 0; i < 2; i++ {
			resp := a.postChat(t, token, strings.Replace(multiTurnBody, "%s", "svc", 1), nil)
			assertStatus(t, resp, http.StatusOK)
			_ = readBody(t, resp)
		}
		// 决策失败把 routerBreakers 打开后，转发照常发生（每次请求都打到候选上游）。
		if got := a.rec.Calls(); got != 2 {
			t.Fatalf("upstream calls = %d, want 2 (the decision breaker must not skip provider attempts)", got)
		}
	})
}
